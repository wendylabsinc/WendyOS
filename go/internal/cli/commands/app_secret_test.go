package commands

import (
	"bytes"
	"context"
	"crypto/hpke"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrykey"
	"io"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

const secretApp = "sh.wendy.example"

// secretStore is what the fake cloud keeps of secrets and sessions.
type secretStore struct {
	chain           [][]byte
	versions        map[string]*cloudpb.SignedSecretVersion // scope -> the stored request
	current         map[string]*cloudpb.SecretInfo          // name -> current version
	wraps           []*cloudpb.KeyWrap
	required        map[string][]string // release -> required_secret_names
	failWraps       int                 // AddWraps calls to fail first
	loseWrapReplies bool
	setErr          error
	joined          int64                             // when the caller joined; versions are made at 100
	substitute      func(*cloudpb.GetMyWrapsResponse) // what a dishonest cloud serves
}

// carries is Cloud's check of a statement: exactly the revision's secrets,
// each value byte-equal to the stored one.
func (f *fakeRegistry) carries(a *cloudpb.DeviceAssignment, refs []*cloudpb.SecretRef) bool {
	var got []*cloudpb.SecretRef
	for _, s := range a.GetSecrets() {
		v := s.GetValue()
		stored := f.secrets.versions[v.GetAppId()+"/"+v.GetName()+"/"+strconv.Itoa(int(v.GetVersion()))]
		var set interface {
			proto.Message
			GetValue() *cloudpb.SealedSecret
		} = &cloudpb.SetSecretRequest{}
		if stored.GetSetRequest().GetPayloadType() == registrycrypto.DeviceSecretPayloadType {
			set = &cloudpb.SetDeviceSecretRequest{}
		}
		if proto.Unmarshal(stored.GetSetRequest().GetPayload(), set) != nil || !proto.Equal(set.GetValue(), v) {
			return false
		}
		got = append(got, &cloudpb.SecretRef{Name: v.GetName(), Version: v.GetVersion()})
	}
	return sameSecrets(got, refs)
}

// fakeSecrets is cloud's own ArtifactRegistryService: secrets only. Release
// data is the registry's.
type fakeSecrets struct {
	reg *fakeRegistry
	cloudpb.UnimplementedArtifactRegistryServiceServer
}

func (f fakeSecrets) SetSecret(_ context.Context, in *cloudpb.SignedRequest) (*cloudpb.SetSecretResponse, error) {
	r := f.reg
	r.mu.Lock()
	defer r.mu.Unlock()
	var req cloudpb.SetSecretRequest
	if err := r.accept(cloudpb.ArtifactRegistryService_SetSecret_FullMethodName, in, &req); err != nil {
		return nil, err
	}
	v := req.GetValue()
	if r.secrets.setErr != nil {
		return nil, r.secrets.setErr
	}
	if v.GetVersion() != r.secrets.current[v.GetName()].GetVersion()+1 {
		return nil, status.Error(codes.Aborted, "not the next version")
	}
	info := &cloudpb.SecretInfo{AppId: v.GetAppId(), Name: v.GetName(), Version: v.GetVersion(), SecretKeyId: v.GetSecretKeyId()}
	r.secrets.current[v.GetName()] = info
	r.secrets.versions[v.GetAppId()+"/"+v.GetName()+"/"+strconv.Itoa(int(v.GetVersion()))] = &cloudpb.SignedSecretVersion{SetRequest: in, ChainDer: r.secrets.chain}
	return &cloudpb.SetSecretResponse{Secret: info}, nil
}

func (f fakeSecrets) ListSecrets(context.Context, *cloudpb.ListSecretsRequest) (*cloudpb.ListSecretsResponse, error) {
	r := f.reg
	r.mu.Lock()
	defer r.mu.Unlock()
	resp := &cloudpb.ListSecretsResponse{}
	for _, s := range r.secrets.current {
		resp.Secrets = append(resp.Secrets, s)
	}
	return resp, nil
}

func (f fakeSecrets) AddWraps(_ context.Context, in *cloudpb.SignedRequest) (*cloudpb.AddWrapsResponse, error) {
	r := f.reg
	r.mu.Lock()
	defer r.mu.Unlock()
	var req cloudpb.AddWrapsRequest
	if err := r.accept(cloudpb.ArtifactRegistryService_AddWraps_FullMethodName, in, &req); err != nil {
		return nil, err
	}
	if r.secrets.failWraps > 0 {
		r.secrets.failWraps--
		return nil, status.Error(codes.Unavailable, "try again")
	}
	for _, w := range req.GetWraps() {
		if w.GetScope().GetSecretVersion() == "" || w.GetRecipientKind() != cloudpb.RecipientKind_RECIPIENT_KIND_USER {
			return nil, status.Error(codes.InvalidArgument, "secret user wraps only")
		}
		var set cloudpb.SetSecretRequest
		if proto.Unmarshal(r.secrets.versions[w.GetScope().GetSecretVersion()].GetSetRequest().GetPayload(), &set) != nil || set.GetValue().GetSecretKeyId() != w.GetScope().GetKeyId() {
			return nil, status.Error(codes.NotFound, "no such version of that secret")
		}
		if slices.ContainsFunc(r.secrets.wraps, func(old *cloudpb.KeyWrap) bool {
			return old.GetScope().GetSecretVersion() == w.GetScope().GetSecretVersion() && old.GetRecipientKeyId() == w.GetRecipientKeyId() && !proto.Equal(old, w)
		}) {
			return nil, status.Error(codes.AlreadyExists, "a different wrap or sealed key is already stored there")
		}
	}
	for _, w := range req.GetWraps() {
		if !slices.ContainsFunc(r.secrets.wraps, func(old *cloudpb.KeyWrap) bool { return proto.Equal(old, w) }) {
			r.secrets.wraps = append(r.secrets.wraps, w)
		}
	}
	if r.secrets.loseWrapReplies {
		return nil, status.Error(codes.Unavailable, "wraps stored but response lost")
	}
	return &cloudpb.AddWrapsResponse{Stored: uint32(len(req.GetWraps()))}, nil
}

func (f fakeSecrets) GetMyWraps(_ context.Context, in *cloudpb.GetMyWrapsRequest) (*cloudpb.GetMyWrapsResponse, error) {
	r := f.reg
	r.mu.Lock()
	defer r.mu.Unlock()
	scope := in.GetScope().GetSecretVersion()
	if scope == "" {
		return nil, status.Error(codes.FailedPrecondition, "release data is served by the registry service, not here")
	}
	resp := &cloudpb.GetMyWrapsResponse{}
	for _, w := range r.secrets.wraps {
		if w.GetScope().GetSecretVersion() == scope && w.GetRecipientKeyId() == in.GetRecipientKeyId() {
			resp.Wraps = append(resp.Wraps, w)
		}
	}
	if len(resp.Wraps) > 0 {
		resp.SecretVersions = []*cloudpb.SignedSecretVersion{proto.Clone(r.secrets.versions[scope]).(*cloudpb.SignedSecretVersion)}
	} else if r.secrets.versions[scope] != nil {
		k := fakeDirectory{r}.key(in.GetRecipientKeyId())
		resp.Missing = &cloudpb.MissingAccess{SessionApproved: k.GetApproval() != nil, ItemCreatedAt: timestamppb.New(time.Unix(100, 0)), MemberSince: timestamppb.New(time.Unix(r.secrets.joined, 0))}
	}
	if r.secrets.substitute != nil {
		r.secrets.substitute(resp)
	}
	return resp, nil
}

// fakeDirectory adds registration, approval and the app's readers to the
// fake's key directory, with Cloud #1149's rules.
type fakeDirectory struct{ *fakeRegistry }

func (f fakeDirectory) GetRecipientKeys(ctx context.Context, in *cloudpb.GetRecipientKeysRequest) (*cloudpb.GetRecipientKeysResponse, error) {
	if in.GetAppId() == "" {
		return f.fakeRegistry.GetRecipientKeys(ctx, in)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	resp := &cloudpb.GetRecipientKeysResponse{}
	for _, k := range f.keys {
		if strings.Contains(k.GetPrincipal(), "/operator/") {
			resp.Keys = append(resp.Keys, k)
		}
	}
	return resp, nil
}

func registrationOf(k *cloudpb.RecipientKey) *cloudpb.RegisterEncryptionKeyRequest {
	var req cloudpb.RegisterEncryptionKeyRequest
	_ = proto.Unmarshal(k.GetRegistration().GetPayload(), &req)
	return &req
}

func (f fakeDirectory) key(id string) *cloudpb.RecipientKey {
	i := slices.IndexFunc(f.keys, func(k *cloudpb.RecipientKey) bool {
		return registrycrypto.KeyID(registrationOf(k).GetPublicKey()) == id
	})
	if i < 0 {
		return nil
	}
	return f.keys[i]
}

func (f fakeDirectory) RegisterUserEncryptionKey(_ context.Context, in *cloudpb.SignedRequest) (*cloudpb.RegisterEncryptionKeyResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req cloudpb.RegisterEncryptionKeyRequest
	if err := f.accept(cloudpb.KeyDirectoryService_RegisterUserEncryptionKey_FullMethodName, in, &req); err != nil {
		return nil, err
	}
	if f.registerErr != nil {
		return nil, f.registerErr
	}
	id := registrycrypto.KeyID(req.GetPublicKey())
	held := f.key(id)
	if held == nil {
		held = &cloudpb.RecipientKey{Principal: jwsPrincipal(f.t, in), ChainDer: f.secrets.chain}
		f.keys = append(f.keys, held)
	} else if stored := registrationOf(held).GetApprovalPublicKey(); len(stored) > 0 && !bytes.Equal(stored, req.GetApprovalPublicKey()) {
		return nil, status.Error(codes.AlreadyExists, "this key is registered with another approval_public_key")
	}
	held.Registration = in
	return &cloudpb.RegisterEncryptionKeyResponse{KeyId: id}, nil
}

func (f fakeDirectory) ApproveSession(_ context.Context, in *cloudpb.SignedRequest) (*cloudpb.ApproveSessionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req cloudpb.ApproveSessionRequest
	if err := f.accept(cloudpb.KeyDirectoryService_ApproveSession_FullMethodName, in, &req); err != nil {
		return nil, err
	}
	var a cloudpb.SessionApproval
	if err := proto.Unmarshal(req.GetApproval().GetStatement(), &a); err != nil {
		return nil, err
	}
	f.key(a.GetKeyId()).Approval = req.GetApproval()
	return &cloudpb.ApproveSessionResponse{}, nil
}

func jwsPrincipal(t *testing.T, in *cloudpb.SignedRequest) string {
	header := decodeJWSPart(t, strings.Split(string(in.GetSignature()), ".")[0])
	der, _ := base64.StdEncoding.DecodeString(header["x5c"].([]any)[0].(string))
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := certs.TenantPrincipalFromCert(leaf)
	return p
}

// secretWorld is an organization with one tenant CA, a published release, and
// one enrolled device whose key the test holds.
type secretWorld struct {
	t         *testing.T
	op        *registryOp
	fake      *fakeRegistry
	releaseID string
	ca        *x509.Certificate
	caKey     *mldsa.PrivateKey
	deviceKey hpke.PrivateKey
}

func newSecretWorld(t *testing.T) *secretWorld {
	t.Helper()
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	op, fake, releaseID := stepsFixture(t)
	w := &secretWorld{t: t, op: op, fake: fake, releaseID: releaseID}
	var err error
	if w.caKey, err = mldsa.GenerateKey(mldsa.MLDSA65()); err != nil {
		t.Fatal(err)
	}
	w.ca = w.cert(&x509.Certificate{Subject: pkix.Name{CommonName: "tenant"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}, w.caKey.PublicKey())
	fake.keys = nil
	fake.secrets = secretStore{chain: [][]byte{w.ca.Raw}, versions: map[string]*cloudpb.SignedSecretVersion{}, current: map[string]*cloudpb.SecretInfo{}, required: map[string][]string{}}
	w.op = w.session(op.auth, testOperatorSubject, op.key)

	if w.deviceKey, err = registrycrypto.KEM.GenerateKey(); err != nil {
		t.Fatal(err)
	}
	device := certs.DeviceSPIFFEURI(op.org, vectorDevice)
	fake.keys = append(fake.keys, &cloudpb.RecipientKey{Principal: device, ChainDer: fake.secrets.chain, Registration: w.sign(device, "wendycloud.v2.KeyDirectoryService/RegisterDeviceEncryptionKey", device, registrycrypto.Registration(op.org, w.deviceKey.PublicKey()))})
	prev := secretRetryDelay
	secretRetryDelay = 0
	t.Cleanup(func() { secretRetryDelay = prev })
	return w
}

// approvedWorld is a world whose own session is approved, as setting a secret
// needs.
func approvedWorld(t *testing.T) *secretWorld {
	w := newSecretWorld(t)
	w.approve(w.op, w.op.keyID)
	return w
}

func (w *secretWorld) cert(tmpl *x509.Certificate, pub any) *x509.Certificate {
	w.t.Helper()
	tmpl.SerialNumber = big.NewInt(time.Now().UnixNano())
	tmpl.NotBefore, tmpl.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	parent := w.ca
	if parent == nil {
		parent = tmpl
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, w.caKey)
	if err != nil {
		w.t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		w.t.Fatal(err)
	}
	return c
}

func (w *secretWorld) leaf(principal string, pub any) *x509.Certificate {
	u, _ := url.Parse(principal)
	return w.cert(&x509.Certificate{Subject: pkix.Name{CommonName: "leaf"}, URIs: []*url.URL{u}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, pub)
}

// session signs subject in on another machine and registers its key as every
// CLI does today: without an approval key.
func (w *secretWorld) session(base *config.AuthConfig, subject string, key hpke.PrivateKey) *registryOp {
	w.t.Helper()
	keyPEM, err := certs.GenerateMLDSAKeyPair()
	if err != nil {
		w.t.Fatal(err)
	}
	signer, err := certs.ParseSigningPrivateKeyPEM([]byte(keyPEM))
	if err != nil {
		w.t.Fatal(err)
	}
	toPEM := func(c *x509.Certificate) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
	}
	op := *w.op
	op.me = "spiffe://wendy.sh/tenant/" + op.org + "/operator/" + subject
	op.auth = &config.AuthConfig{CloudGRPC: base.CloudGRPC, Certificates: []config.CertificateInfo{{
		PemCertificate: toPEM(w.leaf(op.me, signer.Public())), PemCertificateChain: toPEM(w.ca), PemPrivateKey: keyPEM, PrincipalURI: op.me,
	}}}
	if key == nil {
		if key, err = registrycrypto.KEM.GenerateKey(); err != nil {
			w.t.Fatal(err)
		}
	}
	op.key, op.keyID, op.roots = key, registrycrypto.KeyID(key.PublicKey().Bytes()), []*x509.Certificate{w.ca}
	if err := registrykey.Bind(context.Background(), op.conn, op.auth, key); err != nil {
		w.t.Fatal(err)
	}
	return &op
}

func (w *secretWorld) sign(principal, operation, resource string, msg proto.Message) *cloudpb.SignedRequest {
	w.t.Helper()
	key, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	payload, _ := proto.Marshal(msg)
	sum := sha256.Sum256(payload)
	header, _ := json.Marshal(map[string]any{"alg": "ML-DSA-65", "x5c": []string{base64.StdEncoding.EncodeToString(w.leaf(principal, key.PublicKey()).Raw)}})
	claims, _ := json.Marshal(map[string]any{
		"aud": registrycrypto.BrokerAudience, "body_sha256": base64.RawURLEncoding.EncodeToString(sum[:]), "correlation_id": "c", "nonce": "n",
		"operation": operation, "iat": time.Now().Unix() - 5, "expiry": time.Now().Unix() + 300,
		"target": map[string]any{"tenant": w.op.org, "resource": resource},
	})
	input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	sig, err := key.Sign(rand.Reader, []byte(input), &mldsa.Options{})
	if err != nil {
		w.t.Fatal(err)
	}
	return &cloudpb.SignedRequest{PayloadType: string(msg.ProtoReflect().Descriptor().FullName()), Payload: payload, Signature: []byte(input + "." + base64.RawURLEncoding.EncodeToString(sig))}
}

// confirm answers every confirmation yes and returns the questions asked.
func (w *secretWorld) confirm() *[]string {
	asked := &[]string{}
	askConfirm = func(q string) (bool, error) { *asked = append(*asked, q); return true, nil } // restored by stepsFixture
	return asked
}

func (w *secretWorld) approve(op *registryOp, target string) string {
	w.t.Helper()
	w.confirm()
	var out bytes.Buffer
	if err := op.approveSession(context.Background(), target, &out); err != nil {
		w.t.Fatalf("approve: %v\n%s", err, out.String())
	}
	return out.String()
}

// set sets name to value from op, interactively: every approved session.
func (w *secretWorld) set(op *registryOp, name, value string) string {
	w.t.Helper()
	w.confirm()
	var out bytes.Buffer
	in := secretInput{app: secretApp, name: name, read: func() ([]byte, error) { return []byte(value), nil }}
	if err := op.setSecret(context.Background(), in, &out, true); err != nil {
		w.t.Fatalf("set %s: %v\n%s", name, err, out.String())
	}
	if strings.Contains(out.String(), value) {
		w.t.Fatal("the value was printed")
	}
	return out.String()
}

// delivered opens the newest statement with the agent's own code and the
// device's key.
func (w *secretWorld) delivered() map[string]string {
	w.t.Helper()
	a := w.fake.assigned[len(w.fake.assigned)-1]
	raw, _ := w.deviceKey.Bytes()
	stored, _ := json.Marshal(map[string]any{"principal": a.GetDevice(), "privateKey": raw})
	dir := w.t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "device-encryption-key.json"), stored, 0o600); err != nil {
		w.t.Fatal(err)
	}
	values, err := services.NewAppSecretOpener(dir)(a)
	if err != nil {
		w.t.Fatalf("the device refused the statement: %v", err)
	}
	out := map[string]string{}
	for k, v := range values {
		out[k] = string(v)
	}
	return out
}

func (w *secretWorld) deploy(op *registryOp, secrets ...string) (string, error) {
	a := allFlags(w.releaseID)
	a.tags, a.devices, a.secrets = nil, []string{"packer-01"}, secrets
	var out bytes.Buffer
	err := runDeploy(context.Background(), op, a, &out, false)
	return out.String(), err
}

func (w *secretWorld) update(op *registryOp, c changeFlags) (string, error) {
	c.yes = true
	var out bytes.Buffer
	err := runUpdate(context.Background(), op, secretApp, "line-3", c, &out, false)
	return out.String(), err
}

func wantValues(t *testing.T, got map[string]string, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d secrets delivered, want %d", len(got), len(want))
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s: the delivered bytes differ", k)
		}
	}
}

// A secret set on this computer reaches the device byte for byte; a new
// version reaches it only by an update, a rollback restores the old one, and
// resume and rotate carry the revision's own versions.
func TestSecretVersionsThroughDeployUpdateRollbackResumeRotate(t *testing.T) {
	w := approvedWorld(t)
	ctx := context.Background()
	const v1, v2 = " first\r\nvalue\n", "second"
	w.set(w.op, "DB_PASSWORD", v1)
	call := w.fake.signed(cloudpb.ArtifactRegistryService_SetSecret_FullMethodName)[0]
	if call.resource != "org/"+w.op.org+"/app/"+secretApp || call.header["kid"] != nil || call.header["x5c"] == nil || call.claims["aud"] != registrycrypto.BrokerAudience {
		t.Fatalf("SetSecret was signed as %v %v", call.header["alg"], call.claims["target"])
	}
	if len(w.fake.secrets.wraps) != 1 {
		t.Fatalf("%d wraps, want this computer's only", len(w.fake.secrets.wraps))
	}

	out, err := w.deploy(w.op, "DB_PASSWORD")
	if err != nil || !strings.Contains(out, "Secret DB_PASSWORD version 1, set by") {
		t.Fatalf("deploy: %v\n%s", err, out)
	}
	wantValues(t, w.delivered(), map[string]string{"DB_PASSWORD": v1})

	w.set(w.op, "DB_PASSWORD", v2)
	if n := len(w.fake.assigned); n != 1 {
		t.Fatalf("setting a version sent %d statements", n)
	}
	// An unrelated change keeps the version it has.
	if _, err := w.update(w.op, changeFlags{config: []string{"LOG_LEVEL=debug"}}); err != nil {
		t.Fatal(err)
	}
	wantValues(t, w.delivered(), map[string]string{"DB_PASSWORD": v1})

	out, err = w.update(w.op, changeFlags{secrets: []string{"DB_PASSWORD"}})
	if err != nil || !strings.Contains(out, "Secrets: DB_PASSWORD version 1 → DB_PASSWORD version 2") {
		t.Fatalf("update: %v\n%s", err, out)
	}
	wantValues(t, w.delivered(), map[string]string{"DB_PASSWORD": v2})

	var review bytes.Buffer
	if err := runRollback(ctx, w.op, secretApp, "line-3", changeFlags{to: 1, yes: true}, &review, false); err != nil || !strings.Contains(review.String(), "DB_PASSWORD version 2 → DB_PASSWORD version 1") {
		t.Fatalf("rollback: %v\n%s", err, review.String())
	}
	wantValues(t, w.delivered(), map[string]string{"DB_PASSWORD": v1})

	device := certs.DeviceSPIFFEURI(w.op.org, vectorDevice)
	w.fake.rejectAssign = device
	if _, err := w.update(w.op, changeFlags{secrets: []string{"DB_PASSWORD@2"}}); err == nil {
		t.Fatal("setup: the refused statement was sent")
	}
	w.fake.rejectAssign = ""
	n := len(w.fake.assigned)
	var depID string
	for depID = range w.fake.deploys {
	}
	w.fake.pending[depID] = []*cloudpb.PendingDeviceStatement{{Kind: cloudpb.PendingDeviceStatement_KIND_ASSIGN, DeploymentId: depID, Device: device, Revision: w.fake.deploys[depID].GetRevision()}}
	if err := runResume(ctx, w.op, secretApp, "line-3", changeFlags{yes: true}, io.Discard, false); err != nil || len(w.fake.assigned) != n+1 {
		t.Fatalf("resume: %v", err)
	}
	wantValues(t, w.delivered(), map[string]string{"DB_PASSWORD": v2})

	if err := w.op.rotate(ctx, depID, secretApp, []string{vectorDevice}); err != nil {
		t.Fatal(err)
	}
	wantValues(t, w.delivered(), map[string]string{"DB_PASSWORD": v2})

	if _, err := w.update(w.op, changeFlags{removeSecrets: []string{"DB_PASSWORD"}}); err != nil {
		t.Fatal(err)
	}
	wantValues(t, w.delivered(), nil)
}

func TestDeviceSecretVersionSurvivesDeployAndRollback(t *testing.T) {
	w := approvedWorld(t)
	ctx := context.Background()
	const name = "MODEM_PASSWORD"
	const original = "synthetic device password"
	const grantID = "7dcabc55-788d-4c7a-b6d0-81d4dd3143ff"
	device := certs.DeviceSPIFFEURI(w.op.org, vectorDevice)
	readers := []*cloudpb.LteReader{{Principal: w.op.me, RecipientKeyId: w.op.keyID, PublicKey: w.op.key.PublicKey().Bytes()}}
	target := &cloudpb.DeviceSecretWriteTarget{
		OrganizationId: w.op.org, Device: device, AppId: secretApp, Name: name, GrantId: grantID, GrantRevision: 128,
	}
	write, err := registrycrypto.SealDeviceSecret(target, 1, []byte(original), readers)
	if err != nil {
		t.Fatal(err)
	}
	intent := &cloudpb.LteModemIntent{
		OrganizationId: w.op.org, Device: device, IntentId: grantID, Revision: target.GetGrantRevision(), Readers: readers,
		SecretWrite: &cloudpb.DeviceSecretWriteGrant{AppId: secretApp, Name: name},
	}
	scope := registrycrypto.DeviceSecretScope(write.GetValue())
	w.fake.secrets.versions[scope.GetSecretVersion()] = &cloudpb.SignedSecretVersion{
		SetRequest: w.sign(device, strings.TrimPrefix(cloudpb.DeviceSecretService_SetSecret_FullMethodName, "/"), device, write),
		ChainDer:   w.fake.secrets.chain,
		WriterAuthorization: w.sign(w.op.me, strings.TrimPrefix(cloudpb.LteModemService_SetLteIntent_FullMethodName, "/"),
			registrycrypto.LTEResource(w.op.org, vectorDevice, grantID), intent),
		WriterAuthorizationChainDer: w.fake.secrets.chain,
	}
	w.fake.secrets.current[name] = &cloudpb.SecretInfo{AppId: secretApp, Name: name, Version: 1, SecretKeyId: scope.GetKeyId()}
	w.fake.secrets.wraps = write.GetWraps()

	check := func() {
		t.Helper()
		if !proto.Equal(w.fake.assigned[len(w.fake.assigned)-1].GetSecrets()[0].GetValue(), write.GetValue()) {
			t.Fatal("assignment changed the device's signed sealed value")
		}
		wantValues(t, w.delivered(), map[string]string{name: original})
	}
	if out, err := w.deploy(w.op, name); err != nil {
		t.Fatalf("deploy: %v\n%s", err, out)
	}
	check()
	w.set(w.op, name, "synthetic operator password")
	if out, err := w.update(w.op, changeFlags{secrets: []string{name}}); err != nil {
		t.Fatalf("update: %v\n%s", err, out)
	}
	if err := runRollback(ctx, w.op, secretApp, "line-3", changeFlags{to: 1, yes: true}, io.Discard, false); err != nil {
		t.Fatal(err)
	}
	check()
}

// Another machine of the user and a teammate get a secret once approved, and
// only through the review; a waiting session never does. Each approved
// session of the user can deploy it.
func TestSecretIsSharedWithReviewedApprovedSessionsOnly(t *testing.T) {
	w := newSecretWorld(t)
	laptop := w.session(w.op.auth, testOperatorSubject, nil)
	mate := w.session(w.op.auth, "teammate", nil)
	waiting := w.session(w.op.auth, testOperatorSubject, nil)
	w.fake.users["teammate"] = "mate@example.com"

	unasked := secretInput{app: secretApp, name: "TOKEN", read: func() ([]byte, error) { t.Fatal("asked an unapproved session for the value"); return nil, nil }}
	if err := w.op.setSecret(context.Background(), unasked, io.Discard, true); err == nil || !strings.Contains(err.Error(), "wendy registry session approve") {
		t.Fatalf("an unapproved session set a secret: %v", err)
	}
	w.approve(w.op, w.op.keyID)
	if out := w.approve(laptop, laptop.keyID); !strings.Contains(out, "wendy registry session approve "+laptop.keyID) {
		t.Fatalf("a later session was not sent to an approved one:\n%s", out)
	}
	if err := waiting.approveSession(context.Background(), laptop.keyID, io.Discard); err == nil {
		t.Fatal("a waiting session approved another")
	}
	w.approve(w.op, laptop.keyID)
	w.approve(mate, mate.keyID)

	out := w.set(w.op, "TOKEN", "synthetic-token")
	for _, op := range []*registryOp{laptop, mate} {
		if !strings.Contains(out, "key "+op.keyID) {
			t.Fatalf("the review does not show %s:\n%s", op.keyID, out)
		}
	}
	if strings.Contains(out, waiting.keyID) {
		t.Fatal("the review offers a waiting session")
	}
	ref := registrycrypto.SecretRef{AppID: secretApp, Name: "TOKEN", Version: 1}
	for _, op := range []*registryOp{w.op, laptop, mate} {
		if _, err := op.openSecret(context.Background(), ref); err != nil {
			t.Fatalf("%s: %v", op.me, err)
		}
	}
	if _, err := waiting.openSecret(context.Background(), ref); err == nil || !strings.Contains(err.Error(), "this session has not been approved from your trusted device") {
		t.Fatalf("a waiting session opened the secret: %v", err)
	}

	// Without a review, only this computer and the sessions named.
	in := secretInput{app: secretApp, name: "TOKEN", yes: true, readers: []string{mate.keyID}, read: func() ([]byte, error) { return []byte("synthetic-2"), nil }}
	if err := w.op.setSecret(context.Background(), in, io.Discard, false); err != nil {
		t.Fatal(err)
	}
	ref.Version = 2
	if _, err := mate.openSecret(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	if _, err := laptop.openSecret(context.Background(), ref); err == nil {
		t.Fatal("--yes shared with a session nobody named")
	}
	in.readers = []string{waiting.keyID}
	if err := w.op.setSecret(context.Background(), in, io.Discard, false); err == nil || w.fake.secrets.current["TOKEN"].GetVersion() != 2 {
		t.Fatalf("a waiting --reader was accepted: %v", err)
	}
}

// An existing version is passed on to exactly the sessions confirmed by name,
// without a new version, and the receiver can deploy it and pass it on.
func TestShareExistingSecretVersion(t *testing.T) {
	w := approvedWorld(t)
	ctx := context.Background()
	const value = "synthetic-shared"
	w.set(w.op, "TOKEN", value)
	browser := w.session(w.op.auth, testOperatorSubject, nil)
	mate := w.session(w.op.auth, "teammate", nil)
	ref := registrycrypto.SecretRef{AppID: secretApp, Name: "TOKEN", Version: 1}
	stored := proto.Clone(w.fake.secrets.versions[secretApp+"/TOKEN/1"])
	sent := func() int { return len(w.fake.signed(cloudpb.ArtifactRegistryService_AddWraps_FullMethodName)) }
	refused := func(name, want string, op *registryOp, ids ...string) {
		t.Helper()
		n := sent()
		if err := op.shareSecret(ctx, ref, ids, io.Discard); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", name, err)
		}
		if sent() != n {
			t.Fatalf("%s: a wrap was sent", name)
		}
	}
	w.confirm()
	refused("no other session", "no other approved session", w.op, browser.keyID)
	refused("sharer waiting", "this computer is not approved", browser, w.op.keyID)
	w.approve(browser, browser.keyID)
	w.approve(w.op, browser.keyID)
	w.approve(mate, mate.keyID)
	waiting := w.session(w.op.auth, testOperatorSubject, nil)
	w.confirm()
	refused("waiting", "not another approved session", w.op, browser.keyID, waiting.keyID)
	refused("itself", "not another approved session", w.op, w.op.keyID)
	w.fake.secrets.joined = 50
	refused("no copy", "has not been unlocked for you", mate, browser.keyID)
	w.fake.secrets.joined = 200
	refused("joined later", "before you joined the organization", mate, browser.keyID)
	askConfirm = func(string) (bool, error) { return false, nil }
	refused("nobody chosen", "nobody was chosen", w.op)
	refused("declined", "nothing was shared", w.op, browser.keyID)
	w.fake.secrets.substitute = func(r *cloudpb.GetMyWrapsResponse) {
		r.SecretVersions[0].SetRequest.Payload[len(r.SecretVersions[0].SetRequest.Payload)-1] ^= 1
	}
	w.confirm()
	refused("tampered", "does not verify", w.op, browser.keyID)
	w.fake.secrets.substitute = nil

	// Asked about each by name; only the one answered yes gets it.
	var asked []string
	askConfirm = func(q string) (bool, error) {
		asked = append(asked, q)
		return !strings.Contains(q, mate.keyID), nil
	}
	var out bytes.Buffer
	if err := w.op.shareSecret(ctx, ref, nil, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if len(asked) != 3 || !strings.Contains(strings.Join(asked, "\n"), "teammate") || strings.Contains(out.String(), mate.keyID) || strings.Contains(out.String(), value) {
		t.Fatalf("asked %q\n%s", asked, out.String())
	}
	if _, err := mate.openSecret(ctx, ref); err == nil {
		t.Fatal("shared with a session answered no")
	}

	// The receiver passes it on; the first one already has it.
	if _, err := browser.openSecret(ctx, ref); err != nil {
		t.Fatal(err)
	}
	w.confirm()
	out.Reset()
	ref.Version = 0 // the current one
	if err := browser.shareSecret(ctx, ref, []string{w.op.keyID, mate.keyID}, &out); err != nil || !strings.Contains(out.String(), "already has a copy") {
		t.Fatalf("%v\n%s", err, out.String())
	}
	ref.Version = 1
	if _, err := mate.openSecret(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if w.fake.secrets.current["TOKEN"].GetVersion() != 1 || !proto.Equal(stored, w.fake.secrets.versions[secretApp+"/TOKEN/1"]) {
		t.Fatal("sharing changed the version")
	}
}

// Every client remembers a member's first session; a new one is pointed out.
func TestSecretReviewPointsOutANewFirstSession(t *testing.T) {
	w := approvedWorld(t)
	mate := w.session(w.op.auth, "teammate", nil)
	w.approve(mate, mate.keyID)
	if out := w.set(w.op, "TOKEN", "synthetic"); strings.Contains(out, "Warning") {
		t.Fatalf("a first share warns:\n%s", out)
	}
	w.fake.keys = slices.DeleteFunc(w.fake.keys, func(k *cloudpb.RecipientKey) bool { return k.GetPrincipal() == mate.me })
	again := w.session(w.op.auth, "teammate", nil)
	w.approve(again, again.keyID)
	if out := w.set(w.op, "TOKEN", "synthetic"); !strings.Contains(out, "Warning: the first approved session of") {
		t.Fatalf("a changed first session is not pointed out:\n%s", out)
	}
}

// Approval keeps the registry key and what it opens, is only ever added on
// request, and a later registration of the same key still succeeds.
func TestApprovalKeepsTheExistingKeyAndIsOptIn(t *testing.T) {
	w := newSecretWorld(t)
	mine := func() *cloudpb.RegisterEncryptionKeyRequest {
		return registrationOf(fakeDirectory{w.fake}.key(w.op.keyID))
	}
	if r := mine(); len(r.GetApprovalPublicKey()) != 0 || r.GetMachineName() != "" {
		t.Fatal("a normal registration carries approval fields")
	}
	askConfirm = func(string) (bool, error) { return false, nil }
	if err := w.op.approveSession(context.Background(), w.op.keyID, io.Discard); err == nil || len(mine().GetApprovalPublicKey()) != 0 {
		t.Fatalf("a declined approval registered: %v", err)
	}
	before := w.op.keyID
	w.approve(w.op, w.op.keyID)
	if len(mine().GetApprovalPublicKey()) == 0 || registrycrypto.KeyID(w.op.key.PublicKey().Bytes()) != before {
		t.Fatal("approval replaced the key")
	}
	if _, key, err := w.op.openRelease(context.Background(), w.releaseID, ""); err != nil {
		t.Fatalf("the release no longer opens: %v", err)
	} else {
		clear(key)
	}
	if err := registrykey.Bind(context.Background(), w.op.conn, w.op.auth, w.op.key); err != nil {
		t.Fatalf("registering the approved key again: %v", err)
	}
	if _, keys, _, err := w.op.mySessions(context.Background()); err != nil || len(keys) != 1 || !keys[0].Approved {
		t.Fatalf("the approval was lost: %v", err)
	}
}

// What Cloud serves is never trusted: a version it changed, or a set of
// secrets that is not the confirmed one, reaches no device.
func TestSecretRefusals(t *testing.T) {
	w := approvedWorld(t)
	w.set(w.op, "A", "synthetic-a")
	w.set(w.op, "B", "synthetic-b")
	refused := func(name, want string, secrets ...string) {
		t.Helper()
		_, err := w.deploy(w.op, secrets...)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Fatalf("%s: the error repeats a value", name)
		}
		if len(w.fake.assigned) != 0 {
			t.Fatalf("%s: a device got a statement", name)
		}
	}
	refused("a value in the flag", "never a value", "A=hunter2")
	refused("unknown", "has no secret C", "C")
	refused("twice", "selected twice", "A", "A@1")
	refused("version not set", "cannot open", "A@9")

	other := w.fake.secrets.versions[secretApp+"/B/1"]
	w.fake.secrets.substitute = func(r *cloudpb.GetMyWrapsResponse) {
		if len(r.SecretVersions) > 0 {
			r.SecretVersions[0] = other
		}
	}
	refused("another secret's version", "does not verify", "A")
	w.fake.secrets.substitute = func(r *cloudpb.GetMyWrapsResponse) {
		if len(r.SecretVersions) > 0 {
			r.SecretVersions[0].SetRequest.Payload[len(r.SecretVersions[0].SetRequest.Payload)-1] ^= 1
		}
	}
	refused("tampered", "does not verify", "A")
	w.fake.secrets.substitute = nil
	if len(w.fake.deploys) != 0 {
		t.Fatal("a refused selection was recorded")
	}

	w.fake.secrets.required[w.releaseID] = []string{"A"}
	if out, err := w.deploy(w.op); err != nil || !strings.Contains(out, "Secret A version 1") {
		t.Fatalf("a required secret is not included: %v\n%s", err, out)
	}
	if _, err := w.update(w.op, changeFlags{removeSecrets: []string{"A"}}); err == nil || !strings.Contains(err.Error(), "needs the secret A") {
		t.Fatalf("a required secret was removed: %v", err)
	}
	if _, err := w.update(w.op, changeFlags{config: []string{"A=x"}}); err == nil || !strings.Contains(err.Error(), "both a setting and a secret") {
		t.Fatalf("a name used twice: %v", err)
	}
	w.fake.tamper = func(d *cloudpb.Deployment) { d.Secrets = nil }
	n := len(w.fake.assigned)
	if _, err := w.update(w.op, changeFlags{secrets: []string{"B"}}); err == nil || len(w.fake.assigned) != n {
		t.Fatalf("Cloud dropped the secrets and a device was told: %v", err)
	}
}

// A held statement is not sent, and an earlier report of the same release
// does not end the wait for it.
func TestHeldSecretInstructionIsNotSentNorDone(t *testing.T) {
	w := approvedWorld(t)
	prevPoll := deployPoll
	deployPoll = time.Millisecond
	t.Cleanup(func() { deployPoll = prevPoll })
	w.set(w.op, "A", "synthetic-a")
	w.fake.hold = true
	// other is a report of the same release, applied, about another
	// instruction: with an entry far above any of this deployment.
	polls := 0
	other := func(s *cloudpb.AssetApp) { s.PostboxEntryId, s.CorrelationId = 41+int64(polls), "another" }
	deploy := func(name string) (string, error) {
		polls = 0
		a := allFlags(w.releaseID)
		a.tags, a.devices, a.secrets, a.name, a.move = nil, []string{"packer-01"}, []string{"A"}, name, true
		a.wait, a.waitTimeout = true, 100*time.Millisecond
		var out bytes.Buffer
		err := runDeploy(context.Background(), w.op, a, &out, false)
		return out.String(), err
	}
	w.fake.report = func(s *cloudpb.AssetApp) { polls++; other(s) }
	var out string
	var err error
	logged := captureStderr(t, func() { out, err = deploy("held") })
	if err == nil || polls < 2 || !strings.Contains(err.Error(), "stopped waiting") || strings.Contains(out, "running  ") || !strings.Contains(out, heldDetail) {
		t.Fatalf("held, %d polls: %v\n%s", polls, err, out)
	}
	if strings.Contains(logged, "Sent ") || !strings.Contains(logged, "Signed for ") {
		t.Fatalf("held, log: %s", logged)
	}
	// Relayed and reported before the first read, or only later.
	for name, reportedAt := range map[string]int{"immediate": 1, "delayed": 4} {
		w.fake.report = func(s *cloudpb.AssetApp) {
			if polls++; polls < reportedAt {
				other(s)
			}
		}
		if out, err := deploy(name); err != nil || polls != reportedAt {
			t.Fatalf("%s: done after %d polls: %v\n%s", name, polls, err, out)
		}
	}
	w.fake.report = func(s *cloudpb.AssetApp) { s.Outcome = cloudpb.ApplyOutcome_APPLY_OUTCOME_APPLY_FAILED }
	if _, err := deploy("failed"); err == nil || !strings.Contains(err.Error(), "1 device failed") {
		t.Fatalf("a failed report: %v", err)
	}
	var resumed bytes.Buffer
	if err := runResume(context.Background(), w.op, secretApp, "held", changeFlags{yes: true}, &resumed, false); err != nil || strings.Contains(resumed.String(), "has its instruction") {
		t.Fatalf("resume: %v\n%s", err, resumed.String())
	}
}

// A device that missed version 2 still has version 1: rolling back to it owes
// the device nothing. One that lacks the content is still reported.
func TestRollbackToContentTheDeviceStillHas(t *testing.T) {
	w := approvedWorld(t)
	ctx := context.Background()
	w.set(w.op, "A", "synthetic-1")
	if _, err := w.deploy(w.op, "A"); err != nil {
		t.Fatal(err)
	}
	w.set(w.op, "A", "synthetic-2")
	device := certs.DeviceSPIFFEURI(w.op.org, vectorDevice)
	w.fake.rejectAssign = device
	if _, err := w.update(w.op, changeFlags{secrets: []string{"A"}}); err == nil {
		t.Fatal("setup: the device got version 2")
	}
	w.fake.rejectAssign = ""
	var out bytes.Buffer
	if err := runRollback(ctx, w.op, secretApp, "line-3", changeFlags{to: 1, yes: true}, &out, false); err != nil || strings.Contains(out.String(), "resume") {
		t.Fatalf("rollback: %v\n%s", err, out.String())
	}
	wantValues(t, w.delivered(), map[string]string{"A": "synthetic-1"})
	// The same by an update that names the version.
	w.fake.rejectAssign = device
	if _, err := w.update(w.op, changeFlags{secrets: []string{"A"}}); err == nil {
		t.Fatal("setup: the device got version 2")
	}
	w.fake.rejectAssign = ""
	if out, err := w.update(w.op, changeFlags{secrets: []string{"A@1"}}); err != nil {
		t.Fatalf("update back: %v\n%s", err, out)
	}
	// Cloud owes the device a statement and leaves it out.
	w.fake.omit = true
	if _, err := w.update(w.op, changeFlags{secrets: []string{"A"}}); err == nil || !strings.Contains(err.Error(), "did not ask for its instruction") {
		t.Fatalf("a missing assignment passed: %v", err)
	}
	if err := runRollback(ctx, w.op, secretApp, "line-3", changeFlags{to: 2, yes: true}, io.Discard, false); err == nil || !strings.Contains(err.Error(), "did not ask for its instruction") {
		t.Fatalf("a missing assignment passed a rollback: %v", err)
	}
	// Same content, but Cloud says it still owes the device something.
	w.fake.report = func(s *cloudpb.AssetApp) { s.StatementPending = true }
	if err := runRollback(ctx, w.op, secretApp, "line-3", changeFlags{to: 1, yes: true}, io.Discard, false); err == nil || !strings.Contains(err.Error(), "did not ask for its instruction") {
		t.Fatalf("a pending assignment passed: %v", err)
	}
}

// A mistyped --secret holds a value: it stops the command before anything is
// published and is not repeated, also not in a command to retry.
func TestSecretFlagSyntaxIsRefusedFirstAndNeverRepeated(t *testing.T) {
	for _, arg := range []string{"A=hunter2", "A@hunter2", "A@0", "A@", "=hunter2", "hunter-2", ""} {
		a := deployAnswers{app: "app", secrets: []string{"OK", arg}}
		if err := a.checkSteps(); err == nil || strings.Contains(err.Error(), "hunter") {
			t.Errorf("%q: %v", arg, err)
		}
	}
	a := deployAnswers{secrets: []string{"A", "A@1"}}
	if a.checkSteps() == nil {
		t.Error("one secret twice was accepted")
	}
	a.secrets = []string{"A", "B@2"}
	if err := a.checkSteps(); err != nil {
		t.Error(err)
	}
	t.Chdir(t.TempDir()) // no wendy.json: the flag is refused before it is read
	for _, cmd := range []*cobra.Command{newAppPromoteCmd(), newAppDeployCmd()} {
		var out bytes.Buffer
		cmd.SetArgs([]string{"--secret", "A=hunter2"})
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "never a value") || strings.Contains(err.Error()+out.String(), "hunter2") {
			t.Errorf("%s: %v\n%s", cmd.Name(), err, out.String())
		}
	}
}

// A key Cloud revoked for good (removed and re-added member) leads to a new
// key with a warning, not to registering the old one again.
func TestRevokedKeyDirections(t *testing.T) {
	w := newSecretWorld(t)
	ctx := context.Background()
	w.fake.keys = slices.DeleteFunc(w.fake.keys, func(k *cloudpb.RecipientKey) bool { return k.GetPrincipal() == w.op.me })
	w.confirm()
	w.fake.registerErr = status.Error(codes.FailedPrecondition, "this key was revoked")
	err := w.op.approveSession(ctx, w.op.keyID, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "wendy registry key rotate") || !strings.Contains(err.Error(), "Warning:") || strings.Contains(err.Error(), "registry key show") {
		t.Fatalf("revoked: %v", err)
	}
	w.fake.registerErr = status.Error(codes.FailedPrecondition, "try later")
	if err := w.op.approveSession(ctx, w.op.keyID, io.Discard); err == nil || strings.Contains(err.Error(), "rotate") {
		t.Fatalf("another refusal must not cost the key: %v", err)
	}
	w.fake.registerErr = nil
	if err := w.op.approveSession(ctx, w.op.keyID, io.Discard); err == nil || !strings.Contains(err.Error(), "it is now") {
		t.Fatalf("not registered: %v", err)
	}
	if out := w.approve(w.op, w.op.keyID); !strings.Contains(out, "wendy registry key rotate") {
		t.Fatalf("the first approval does not say how to start over:\n%s", out)
	}
}

// The derivation leaves the registry key usable, repeats, and is each key's own.
func TestApprovalKeyDerivation(t *testing.T) {
	var got [][]byte
	for range 2 {
		priv, err := registrycrypto.KEM.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := priv.Bytes()
		before := bytes.Clone(raw)
		for range 2 {
			k, err := registrykey.ApprovalKey(priv)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, k.PublicKey().Bytes())
		}
		if after, _ := priv.Bytes(); !bytes.Equal(before, after) {
			t.Fatal("deriving the approval key changed the registry key")
		}
	}
	if !bytes.Equal(got[0], got[1]) || !bytes.Equal(got[2], got[3]) || bytes.Equal(got[0], got[2]) {
		t.Fatal("the approval key is not a stable function of its registry key")
	}
}

func TestSetSecretFailures(t *testing.T) {
	w := approvedWorld(t)
	set := func() error {
		w.confirm()
		return w.op.setSecret(context.Background(), secretInput{app: secretApp, name: "A", read: func() ([]byte, error) { return []byte("hunter2"), nil }}, io.Discard, true)
	}
	w.fake.secrets.setErr = status.Error(codes.Aborted, "not the next version")
	if err := set(); err == nil || !strings.Contains(err.Error(), "someone else set A") || len(w.fake.secrets.wraps) != 0 {
		t.Fatalf("lost race: %v", err)
	}
	w.fake.secrets.setErr = nil
	w.fake.secrets.failWraps = 2
	if err := set(); err != nil {
		t.Fatalf("a retried upload: %v", err)
	}
	w.fake.secrets.failWraps = 3
	if err := set(); err == nil || !strings.Contains(err.Error(), "key wraps are unconfirmed") || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("a lost upload: %v", err)
	}
	w.fake.secrets.loseWrapReplies = true
	if err := set(); err == nil || !strings.Contains(err.Error(), "Check whether that version opens") {
		t.Fatalf("a lost reply: %v", err)
	}
	ref := registrycrypto.SecretRef{AppID: secretApp, Name: "A", Version: 3}
	if _, err := w.op.openSecret(context.Background(), ref); err != nil {
		t.Fatalf("the version whose response was lost must still open: %v", err)
	}
	askConfirm = func(string) (bool, error) { return false, nil }
	n := len(w.fake.signed(cloudpb.ArtifactRegistryService_SetSecret_FullMethodName))
	in := secretInput{app: secretApp, name: "A", read: func() ([]byte, error) { return []byte("x"), nil }}
	if err := w.op.setSecret(context.Background(), in, io.Discard, true); err == nil || len(w.fake.signed(cloudpb.ArtifactRegistryService_SetSecret_FullMethodName)) != n {
		t.Fatalf("a declined review set the secret: %v", err)
	}
	in.read = func() ([]byte, error) { return nil, errors.New("no value") }
	if err := w.op.setSecret(context.Background(), in, io.Discard, true); err == nil {
		t.Fatal("set without a value")
	}
}

func TestReadSecretValueKeepsBytes(t *testing.T) {
	for _, c := range []struct {
		in string
		ok bool
	}{{"a\r\nb\n", true}, {"", false}} {
		got, err := readSecretValue(strings.NewReader(c.in), io.Discard)
		if (err == nil) != c.ok || c.ok && string(got) != c.in {
			t.Errorf("%d bytes in: %d out, %v", len(c.in), len(got), err)
		}
	}
	// One byte over the limit is kept, so the shared operation refuses it.
	if got, err := readSecretValue(strings.NewReader(strings.Repeat("a", registrycrypto.MaxSecretValue+9)), io.Discard); err != nil || len(got) != registrycrypto.MaxSecretValue+1 {
		t.Errorf("over the limit: %d bytes, %v", len(got), err)
	}
	for _, name := range []string{"", "A=b", "9A", "WENDY_X", "ROS_X", "a-b"} {
		if checkSecretName(name) == nil {
			t.Errorf("name %q accepted", name)
		}
	}
}
