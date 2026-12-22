// Package registryclient implements the encrypted registry operations shared
// by the native Wendy CLI and its browser worker. The caller owns the connection.
package registryclient

import (
	"context"
	"crypto/hpke"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"github.com/wendylabsinc/wendy/go/internal/cli/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
)

var (
	ErrNoRegisteredKey       = errors.New("no registry key registered")
	ErrDeploymentKeyMismatch = errors.New("the deployment key does not match the release")
	ErrNoReleaseKey          = errors.New("this computer does not have the key to open this release. Deploy from the computer or browser that published it.\nTo deploy from here, run wendy app publish in the app's project directory and choose a new tag.")
)

// Client uses the operator's own CAs, private registry key and environment pin.
type Client struct {
	Registry                      grpc.ClientConnInterface
	auth                          *config.AuthConfig
	org                           string
	Principal, KeyID, CustodianID string
	key                           hpke.PrivateKey
	roots                         []*x509.Certificate
	custodian                     []byte
}

func New(auth *config.AuthConfig, key hpke.PrivateKey, reg grpc.ClientConnInterface) (*Client, error) {
	if auth == nil || len(auth.Certificates) == 0 || auth.Certificates[0].TenantUUID() == "" || key == nil {
		return nil, errors.New("the registry needs an operator session")
	}
	custodian, custodianID, err := registrycrypto.CustodianKey(auth.CloudGRPC)
	if err != nil {
		return nil, err
	}
	cert := auth.Certificates[0]
	roots, err := sessionCAs(cert.PemCertificateChain)
	if err != nil {
		return nil, err
	}
	return &Client{
		Registry: reg, auth: auth, org: cert.TenantUUID(), Principal: cert.PrincipalURI,
		key: key, KeyID: registrycrypto.KeyID(key.PublicKey().Bytes()), roots: roots,
		custodian: custodian, CustodianID: custodianID,
	}, nil
}

// sessionCAs are the CA certificates of the operator's own chain, which
// pki-core issued at sign-in: the anchors a served key registration must
// chain to. Cloud never supplies them.
func sessionCAs(chainPEM string) ([]*x509.Certificate, error) {
	chain, err := certs.ParseCertsFromPEM([]byte(chainPEM))
	if err != nil {
		chain = nil
	}
	var cas []*x509.Certificate
	for _, c := range chain {
		if c.BasicConstraintsValid && c.IsCA {
			cas = append(cas, c)
		}
	}
	if len(cas) == 0 {
		return nil, errors.New("the operator session has no CA chain to verify device keys against; run 'wendy auth login'")
	}
	return cas, nil
}

// Verified returns the registered public key of principal from keys, verified
// against the session's CAs, and refuses a principal with none or several.
func (op *Client) Verified(keys []*cloudpb.RecipientKey, principal string) ([]byte, error) {
	var found [][]byte
	registered := false
	for _, k := range keys {
		if k.GetPrincipal() != principal {
			continue
		}
		registered = true
		for _, root := range op.roots {
			pub, err := registrycrypto.VerifyRegistration(k.GetRegistration(), k.GetChainDer(), root, principal, op.org)
			if err == nil {
				if !slices.ContainsFunc(found, func(f []byte) bool { return string(f) == string(pub) }) {
					found = append(found, pub)
				}
				break
			}
		}
	}
	switch len(found) {
	case 0:
		if !registered {
			return nil, ErrNoRegisteredKey
		}
		return nil, errors.New("could not verify the registry key against the organization certificate chain")
	case 1:
		return found[0], nil
	}
	return nil, fmt.Errorf("found %d verified registry keys and cannot tell which one is in use", len(found))
}

// Wrap seals key (named keyID) for one recipient public key in scope.
func (op *Client) Wrap(scope byte, scopeID, keyID string, key []byte, kind cloudpb.RecipientKind, recipient string, pub []byte) (*cloudpb.KeyWrap, error) {
	w := registrycrypto.Wrap{
		OrganizationID: op.org, Scope: scope, ScopeID: scopeID, KeyID: keyID,
		RecipientKind: byte(kind), Recipient: recipient, RecipientKeyID: registrycrypto.KeyID(pub),
	}
	enc, ciphertext, err := w.Seal(pub, key)
	if err != nil {
		return nil, err
	}
	ws := &cloudpb.WrapScope{KeyId: keyID}
	if scope == registrycrypto.ScopeDeployment {
		ws.Scope = &cloudpb.WrapScope_DeploymentId{DeploymentId: scopeID}
	} else {
		ws.Scope = &cloudpb.WrapScope_AppReleaseId{AppReleaseId: scopeID}
	}
	return &cloudpb.KeyWrap{
		Scope: ws, RecipientKind: kind, Recipient: recipient, RecipientKeyId: w.RecipientKeyID,
		Suite: cloudpb.KemSuite_KEM_SUITE_MLKEM768_X25519, Enc: enc, Ciphertext: ciphertext,
	}, nil
}

// OwnWraps wraps key to this machine and to the custodian.
func (op *Client) OwnWraps(scope byte, scopeID string, key []byte) ([]*cloudpb.KeyWrap, error) {
	keyID := registrycrypto.KeyID(key)
	mine, err := op.Wrap(scope, scopeID, keyID, key, cloudpb.RecipientKind_RECIPIENT_KIND_USER, op.Principal, op.key.PublicKey().Bytes())
	if err != nil {
		return nil, err
	}
	custodian, err := op.Wrap(scope, scopeID, keyID, key, cloudpb.RecipientKind_RECIPIENT_KIND_CUSTODIAN, "", op.custodian)
	if err != nil {
		return nil, err
	}
	return []*cloudpb.KeyWrap{mine, custodian}, nil
}

func (op *Client) AddWraps(ctx context.Context, wraps []*cloudpb.KeyWrap, sealed []*cloudpb.SealedContentKey) error {
	var resp cloudpb.AddWrapsResponse
	err := cloudrequest.Invoke(ctx, op.Registry, op.auth, cloudpb.ArtifactRegistryService_AddWraps_FullMethodName,
		&cloudpb.AddWrapsRequest{OrganizationId: op.org, Wraps: wraps, SealedContentKeys: sealed}, &resp)
	if err != nil {
		return fmt.Errorf("adding key wraps: %w", err)
	}
	return nil
}

// Artifact checks the manifest against its own digest and the expected digest, if supplied.
func (op *Client) Artifact(ctx context.Context, releaseID, want string) (*cloudpb.ArtifactManifest, error) {
	resp, err := cloudpb.NewArtifactRegistryServiceClient(op.Registry).GetArtifact(ctx, &cloudpb.GetArtifactRequest{OrganizationId: op.org, AppReleaseId: releaseID})
	if err != nil {
		return nil, fmt.Errorf("reading release %s: %w", releaseID, err)
	}
	m := resp.GetManifest()
	sum := sha256.Sum256(m.GetOciManifest())
	if m.GetManifestDigest() != "sha256:"+hex.EncodeToString(sum[:]) {
		return nil, fmt.Errorf("release %s: the served manifest does not match its digest", releaseID)
	}
	if want != "" && m.GetManifestDigest() != want {
		return nil, fmt.Errorf("release %s is %s, not %s", releaseID, m.GetManifestDigest(), want)
	}
	return m, nil
}

// OpenRelease checks the manifest and opens the release key for deployment.
func (op *Client) OpenRelease(ctx context.Context, id, digest string) (*cloudpb.ArtifactManifest, []byte, error) {
	m, err := op.Artifact(ctx, id, digest)
	if err != nil {
		return nil, nil, err
	}
	key, err := op.ContentKey(ctx, id, m)
	return m, key, err
}

// ContentKey opens this machine's release-scope wrap of the content key.
func (op *Client) ContentKey(ctx context.Context, releaseID string, m *cloudpb.ArtifactManifest) ([]byte, error) {
	wraps, err := op.ReleaseWraps(ctx, releaseID, m)
	if err != nil {
		return nil, err
	}
	for _, w := range wraps {
		if w.GetRecipientKeyId() == op.KeyID {
			return op.Open(w, registrycrypto.ScopeRelease, releaseID)
		}
	}
	return nil, ErrNoReleaseKey
}

// ReleaseWraps lists this operator's keys with access to one immutable release.
func (op *Client) ReleaseWraps(ctx context.Context, releaseID string, m *cloudpb.ArtifactManifest) ([]*cloudpb.KeyWrap, error) {
	resp, err := cloudpb.NewArtifactRegistryServiceClient(op.Registry).GetMyWraps(ctx, &cloudpb.GetMyWrapsRequest{
		OrganizationId: op.org, Scope: &cloudpb.WrapScope{Scope: &cloudpb.WrapScope_AppReleaseId{AppReleaseId: releaseID}, KeyId: m.GetContentKeyId()},
	})
	if err != nil {
		return nil, fmt.Errorf("reading this machine's wraps of release %s: %w", releaseID, err)
	}
	for _, w := range resp.GetWraps() {
		if w.GetScope().GetAppReleaseId() != releaseID || w.GetScope().GetKeyId() != m.GetContentKeyId() ||
			w.GetRecipient() != op.Principal || w.GetRecipientKind() != cloudpb.RecipientKind_RECIPIENT_KIND_USER {
			return nil, errors.New("registry returned a key for another operator or release")
		}
	}
	return resp.GetWraps(), nil
}

func (op *Client) Open(w *cloudpb.KeyWrap, scope byte, scopeID string) ([]byte, error) {
	if w.GetRecipientKeyId() != op.KeyID || w.GetRecipient() != op.Principal || w.GetRecipientKind() != cloudpb.RecipientKind_RECIPIENT_KIND_USER ||
		w.GetSuite() != cloudpb.KemSuite_KEM_SUITE_MLKEM768_X25519 {
		return nil, errors.New("unexpected registry key recipient or suite")
	}
	return registrycrypto.Wrap{
		OrganizationID: op.org, Scope: scope, ScopeID: scopeID, KeyID: w.GetScope().GetKeyId(),
		RecipientKind: byte(cloudpb.RecipientKind_RECIPIENT_KIND_USER), Recipient: op.Principal, RecipientKeyID: op.KeyID,
	}.Open(op.key, w.GetEnc(), w.GetCiphertext())
}

// NewDeploymentKey seals the content key under a fresh deployment key and
// wraps that key to this machine and the custodian.
func (op *Client) NewDeploymentKey(ctx context.Context, deploymentID string, m *cloudpb.ArtifactManifest, contentKey []byte) ([]byte, *cloudpb.SealedContentKey, error) {
	key := registrycrypto.NewKey()
	sk := registrycrypto.SealedKey{
		OrganizationID: op.org, DeploymentID: deploymentID, ManifestDigest: m.GetManifestDigest(),
		ContentKeyID: m.GetContentKeyId(), DeploymentKeyID: registrycrypto.KeyID(key),
	}
	nonce, ciphertext, err := sk.Seal(key, contentKey)
	if err != nil {
		clear(key)
		return nil, nil, err
	}
	sealed := &cloudpb.SealedContentKey{
		DeploymentId: deploymentID, ManifestDigest: sk.ManifestDigest, ContentKeyId: sk.ContentKeyID,
		DeploymentKeyId: sk.DeploymentKeyID, Nonce: nonce, Ciphertext: ciphertext,
	}
	wraps, err := op.OwnWraps(registrycrypto.ScopeDeployment, deploymentID, key)
	if err != nil {
		clear(key)
		return nil, nil, err
	}
	if err := op.AddWraps(ctx, wraps, []*cloudpb.SealedContentKey{sealed}); err != nil {
		clear(key)
		return nil, nil, err
	}
	return key, sealed, nil
}

// ExistingDeploymentKey checks the encrypted binding before reusing a key.
// A missing key is a normal result after creation or a failed upload.
func (op *Client) ExistingDeploymentKey(ctx context.Context, deploymentID string, m *cloudpb.ArtifactManifest, repair bool) ([]byte, *cloudpb.SealedContentKey, error) {
	resp, err := cloudpb.NewArtifactRegistryServiceClient(op.Registry).GetMyWraps(ctx, &cloudpb.GetMyWrapsRequest{
		OrganizationId: op.org, Scope: &cloudpb.WrapScope{Scope: &cloudpb.WrapScope_DeploymentId{DeploymentId: deploymentID}},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("reading this machine's wraps of deployment %s: %w", deploymentID, err)
	}
	wraps := resp.GetWraps()
	for i := len(wraps) - 1; i >= 0; i-- { // newest last
		w := wraps[i]
		j := slices.IndexFunc(resp.GetSealedContentKeys(), func(s *cloudpb.SealedContentKey) bool { return s.GetDeploymentKeyId() == w.GetScope().GetKeyId() })
		if w.GetRecipientKeyId() != op.KeyID || j < 0 {
			continue
		}
		sealed := resp.GetSealedContentKeys()[j]
		if w.GetScope().GetDeploymentId() != deploymentID || sealed.GetDeploymentId() != deploymentID ||
			sealed.GetContentKeyId() != m.GetContentKeyId() || sealed.GetManifestDigest() != m.GetManifestDigest() {
			if repair {
				continue
			}
			return nil, nil, ErrDeploymentKeyMismatch
		}
		key, err := op.Open(w, registrycrypto.ScopeDeployment, deploymentID)
		if err != nil {
			return nil, nil, fmt.Errorf("deployment %s: %w", deploymentID, err)
		}
		// Open the sealed key so the digest signed into assignments is the
		// one it is bound to, not just what Cloud lists beside it.
		contentKey, err := registrycrypto.SealedKey{
			OrganizationID: op.org, DeploymentID: deploymentID, ManifestDigest: sealed.GetManifestDigest(),
			ContentKeyID: sealed.GetContentKeyId(), DeploymentKeyID: sealed.GetDeploymentKeyId(),
		}.Open(key, sealed.GetNonce(), sealed.GetCiphertext())
		if err != nil {
			clear(key)
			return nil, nil, fmt.Errorf("deployment %s: its sealed release key does not open: %w", deploymentID, err)
		}
		clear(contentKey)
		return key, sealed, nil
	}
	return nil, nil, nil
}
