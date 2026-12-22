// Package registrykey owns session encryption keys and their operator-signed
// registrations with Wendy Cloud. Callers persist the updated session.
package registrykey

import (
	"crypto/hkdf"
	"crypto/mldsa"
	"crypto/sha256"
	"os"
	"strings"
	"unicode/utf8"

	"context"
	"crypto/hpke"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Register generates a missing key and registers it unless already bound.
// Even after a failed registration, the caller should save the key for retry.
func Register(ctx context.Context, auth *config.AuthConfig) error {
	priv, err := SessionKey(auth)
	if err != nil {
		return err
	}
	if auth.RegistryKeyID == registrycrypto.KeyID(priv.PublicKey().Bytes()) {
		return nil
	}
	return cloudsession.With(ctx, auth, cloudaccess.EnsureCloudAccessToken, func(ctx context.Context, conn grpc.ClientConnInterface) error {
		return Bind(ctx, conn, auth, priv)
	})
}

// RevokedKeyError is Cloud's answer that this computer's key is revoked for
// good, by its owner or because they were removed from the organization.
type RevokedKeyError struct{ err error }

func (e *RevokedKeyError) Error() string {
	return "Cloud has revoked this computer's registry key, and a revoked key never comes back. Replace it with: wendy registry key rotate\n" +
		"Warning: this computer then no longer opens what was shared with the old key. Approve it again, and ask someone with access to share secrets with it"
}
func (e *RevokedKeyError) Unwrap() error { return e.err }

// ApprovalKey is the session's ML-DSA-65 approval key, derived from its
// registry key: the two live and end together, and an older CLI that rewrites
// the saved session cannot drop one of them (Cloud takes an approval key once).
func ApprovalKey(priv hpke.PrivateKey) (*mldsa.PrivateKey, error) {
	raw, err := priv.Bytes() // the key's own memory: never clear it
	if err != nil {
		return nil, err
	}
	seed, err := hkdf.Key(sha256.New, raw, nil, "wendy-cli-session-approval-key-v1", mldsa.PrivateKeySize)
	if err != nil {
		return nil, err
	}
	defer clear(seed)
	return mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
}

// ApprovableRegistration is the session's registration with its approval key
// and the name the user recognizes it by.
func ApprovableRegistration(org string, priv hpke.PrivateKey) (*cloudpb.RegisterEncryptionKeyRequest, error) {
	key, err := ApprovalKey(priv)
	if err != nil {
		return nil, err
	}
	req := registrycrypto.Registration(org, priv.PublicKey())
	req.ApprovalPublicKey = key.PublicKey().Bytes()
	host, _ := os.Hostname()
	if utf8.ValidString(host) {
		for len(host) > registrycrypto.MaxMachineName {
			_, n := utf8.DecodeLastRuneInString(host)
			host = host[:len(host)-n]
		}
		req.MachineName = host
	}
	return req, nil
}

// Bind sends the operator-signed RegisterUserEncryptionKey and
// marks the key bound once Cloud acknowledges this key's id.
func Bind(ctx context.Context, conn grpc.ClientConnInterface, auth *config.AuthConfig, priv hpke.PrivateKey) error {
	org := auth.Certificates[0].TenantUUID()
	err := Send(ctx, conn, auth, registrycrypto.Registration(org, priv.PublicKey()))
	if status.Code(err) == codes.AlreadyExists {
		// The key has an approval key (wendy registry session approve), and
		// Cloud takes it again only with that one.
		req, keyErr := ApprovableRegistration(org, priv)
		if keyErr != nil {
			return keyErr
		}
		err = Send(ctx, conn, auth, req)
	}
	return err
}

// Send registers a prepared key and checks the returned key identity.
func Send(ctx context.Context, conn grpc.ClientConnInterface, auth *config.AuthConfig, req *cloudpb.RegisterEncryptionKeyRequest) error {
	keyID := registrycrypto.KeyID(req.GetPublicKey())
	var resp cloudpb.RegisterEncryptionKeyResponse
	if err := cloudrequest.Invoke(ctx, conn, auth, cloudpb.KeyDirectoryService_RegisterUserEncryptionKey_FullMethodName, req, &resp); err != nil {
		// Cloud gives the reason only as text; its other refusals of this kind
		// can be retried.
		if s := status.Convert(err); s.Code() == codes.FailedPrecondition && strings.Contains(s.Message(), "key was revoked") {
			return &RevokedKeyError{err}
		}
		return fmt.Errorf("registering the registry key with Cloud: %w", err)
	}
	if resp.GetKeyId() != keyID {
		return fmt.Errorf("Cloud registered registry key %q, not this machine's %q", resp.GetKeyId(), keyID)
	}
	auth.RegistryKeyID = keyID
	return nil
}

// SessionKey returns the session's registry key, generating one (and
// clearing the bound marker) when the session has none.
func SessionKey(auth *config.AuthConfig) (hpke.PrivateKey, error) {
	stored, err := auth.RegistryKey()
	if err != nil {
		return nil, fmt.Errorf("loading the registry key: %w", err)
	}
	if stored == "" {
		priv, err := registrycrypto.KEM.GenerateKey()
		if err != nil {
			return nil, err
		}
		raw, err := priv.Bytes()
		if err != nil {
			return nil, err
		}
		auth.RegistryPrivateKey, auth.RegistryKeyID = base64.StdEncoding.EncodeToString(raw), ""
		return priv, nil
	}
	raw, err := base64.StdEncoding.DecodeString(stored)
	if err != nil {
		return nil, errors.New("stored registry key is invalid; run 'wendy registry key rotate'")
	}
	priv, err := registrycrypto.KEM.NewPrivateKey(raw)
	if err != nil {
		return nil, errors.New("stored registry key is invalid; run 'wendy registry key rotate'")
	}
	return priv, nil
}

// Keep keeps this machine's registry key across sign-ins of the
// same operator on the same session; another principal starts without one.
func Keep(cfg *config.Config, entry *config.AuthConfig) {
	for _, prior := range cfg.Auth {
		if cloudaccess.SameOAuthSession(&prior, entry) && len(prior.Certificates) > 0 && prior.Certificates[0].PrincipalURI == entry.Certificates[0].PrincipalURI {
			entry.RegistryPrivateKey, entry.RegistryKeyID = prior.RegistryPrivateKey, prior.RegistryKeyID
		}
	}
}
