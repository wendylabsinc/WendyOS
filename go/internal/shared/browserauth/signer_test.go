package browserauth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	cloud "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

type platformKey struct {
	key *mldsa.PrivateKey
	err error
}

func (p *platformKey) Public() crypto.PublicKey { return p.key.Public() }
func (p *platformKey) Sign(r io.Reader, m []byte, opts crypto.SignerOpts) ([]byte, error) {
	if p.err != nil {
		return nil, p.err
	}
	return p.key.Sign(r, m, opts)
}
func (p *platformKey) CreateSigner() (crypto.Signer, []byte, error) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	p.key = key
	return p, []byte("protected-reference"), err
}
func (p *platformKey) RestoreSigner(ref []byte) (crypto.Signer, error) {
	if string(ref) != "protected-reference" {
		return nil, errors.New("bad reference")
	}
	return p, p.err
}

func startOpaque(t *testing.T, store CredentialStore, p *platformKey) *Session {
	t.Helper()
	s, _ := setupLogin(t, nil, func(s *Session) (string, error) {
		s.Keys, s.Store = p, store
		return s.Begin(t.Context(), "", "", "http://localhost:5173/auth/callback")
	})
	return s
}

func TestOpaqueIdentity(t *testing.T) {
	ctx := t.Context()
	store, p := new(memoryStore), new(platformKey)
	s := startOpaque(t, store, p)
	if _, err := s.Complete(ctx, "valid-code", s.state, testIssuer); err != nil {
		t.Fatal(err)
	}
	checkRecord := func() {
		t.Helper()
		var saved savedSession
		if json.Unmarshal(store.raw, &saved) != nil || saved.Version != 3 || string(saved.KeyReference) != "protected-reference" || saved.PrivateKey != "" || saved.Certificate.PemPrivateKey != "" || bytes.Contains(store.raw, []byte("PRIVATE KEY")) {
			t.Fatal("opaque identity was not saved safely")
		}
	}
	checkRecord()
	previous := s.tokens.Refresh
	next := &Session{Client: s.Client, Store: store, Keys: p}
	if _, err := next.RestoreRotated(ctx); err != nil {
		t.Fatal(err)
	}
	if next.tokens.Refresh == previous {
		t.Fatal("refresh handle did not rotate")
	}
	checkRecord()
	// Drive renewal through the same PKI and DPoP verifier with a due leaf.
	now := time.Now()
	if err := next.refreshNative(ctx, &x509.Certificate{NotBefore: now.Add(-time.Hour), NotAfter: now}, false); err != nil {
		t.Fatal(err)
	}
	checkRecord()
	auth, tenant, err := next.NativeSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cert := auth.Certificates[0]
	if cert.OpaqueSigner == nil || !cloudrequest.IsDPoPBound(&auth) || auth.DPoPPrivateKey != "" {
		t.Fatal("snapshot lost key binding")
	}
	token, key, err := cloudsession.TokenProvider(&auth, func(context.Context, *config.AuthConfig) error { return nil })(ctx)
	if err != nil || key != cert.OpaqueSigner || token != auth.APIKey {
		t.Fatal("missing sender-constrained token", err)
	}
	verify := func(jws []byte) {
		t.Helper()
		parts := strings.Split(string(jws), ".")
		if len(parts) != 3 {
			t.Fatal("malformed JWS")
		}
		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			t.Fatal(err)
		}
		if err = mldsa.Verify(p.key.PublicKey(), []byte(parts[0]+"."+parts[1]), sig, nil); err != nil {
			t.Fatal(err)
		}
	}
	sign, err := cloudrelay.PrincipalSignerWithKey(cert.PemCertificate, cert.OpaqueSigner)
	if err != nil {
		t.Fatal(err)
	}
	grant, err := sign([]byte("test"))
	if err != nil {
		t.Fatal(err)
	}
	verify(grant)
	signed, err := cloudrequest.Sign(ctx, &auth, cloud.KeyDirectoryService_RegisterUserEncryptionKey_FullMethodName, &cloud.RegisterEncryptionKeyRequest{OrganizationId: tenant})
	if err != nil {
		t.Fatal(err)
	}
	verify(signed.Signature)
	pair, err := cert.TLSKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.TLS.PeerCertificates) != 1 || !bytes.Equal(r.TLS.PeerCertificates[0].Raw, pair.Leaf.Raw) {
			t.Error("unexpected TLS peer")
		}
	}))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS13}
	server.StartTLS()
	defer server.Close()
	client := server.Client()
	client.Transport.(*http.Transport).TLSClientConfig.Certificates = []tls.Certificate{pair}
	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	locked := errors.New("locked")
	p.err = locked
	if _, err := sign(nil); !errors.Is(err, locked) || !errors.Is(err, ErrStorage) {
		t.Fatal(err)
	}
	if _, err := next.Restore(ctx); !errors.Is(err, locked) || !errors.Is(err, ErrStorage) {
		t.Fatal(err)
	}
	other := new(platformKey)
	if _, _, err := other.CreateSigner(); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Session{Keys: other, Store: store}).Restore(ctx); err == nil {
		t.Fatal("accepted wrong platform key")
	}
	for _, sw := range []*Session{{Native: true, Store: store}, {Keys: p, Store: &memoryStore{raw: []byte(`{"version":1}`)}}} {
		if _, err := sw.Begin(ctx, "", "", ""); !errors.Is(err, ErrStorage) {
			t.Fatal(err)
		}
		if err := sw.SignOut(ctx); !errors.Is(err, ErrStorage) {
			t.Fatal(err)
		}
	}
	checkRecord()
}

type unavailableStore struct {
	memoryStore
	err error
}

func (s *unavailableStore) Save([]byte) error { return s.err }

func TestOpaqueLoginFailsClosed(t *testing.T) {
	store := &unavailableStore{err: errors.New("locked")}
	s := startOpaque(t, store, new(platformKey))
	if _, err := s.Complete(t.Context(), "valid-code", s.state, testIssuer); !errors.Is(err, store.err) || !errors.Is(err, ErrStorage) {
		t.Fatal(err)
	}
}
