package commands

// Credential setup only. This uninstrumented fixture does not exercise or
// substitute for any production Agent or CLI assertion.
import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/testutil/deliverypki"
)

func TestAuthModesOfflineCredentialFixture(t *testing.T) {
	root := os.Getenv("WENDY_AUTH_MODES_OFFLINE_FIXTURE")
	if !filepath.IsAbs(root) {
		t.Fatal("private absolute fixture directory required")
	}
	f := deliverypki.New(t)
	target := f.MintUntil(t, deliverypki.TargetPrincipal, time.Now().Add(time.Hour))
	operator := f.MintUntil(t, deliverypki.OperatorPrincipal, time.Now().Add(time.Hour))
	state := map[string]any{"enrolled": true, "cloudHost": "https://cloud.invalid", "certPem": target.PEM, "chainPem": f.Chain, "principalURI": deliverypki.TargetPrincipal}
	auth := config.Config{CurrentContext: "offline", CompletionPromptDismissed: true, Auth: []config.AuthConfig{{Name: "offline", CloudGRPC: "cloud.invalid:443", Certificates: []config.CertificateInfo{{PemCertificate: operator.PEM, PemCertificateChain: f.Chain, PemPrivateKey: operator.Key, PrincipalURI: deliverypki.OperatorPrincipal}}}}}
	for name, value := range map[string]any{"provisioning.json": state, "operator.json": auth, "target-public.json": map[string]any{"principal": deliverypki.TargetPrincipal, "spkiFingerprint": fmt.Sprintf("sha256:%x", sha256.Sum256(target.Leaf.RawSubjectPublicKeyInfo)), "notAfter": target.Leaf.NotAfter.UTC().Format(time.RFC3339)}} {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "device-key.pem"), []byte(target.Key), 0600); err != nil {
		t.Fatal(err)
	}
}

// Public-key inputs only: production CLI/Agent own every refusal assertion.
func TestAuthModesPublicKeyFixtures(t *testing.T) {
	root := os.Getenv("WENDY_AUTH_MODES_OFFLINE_FIXTURE")
	if !filepath.IsAbs(root) {
		t.Fatal("private absolute fixture directory required")
	}
	generators := map[string]func() (crypto.Signer, error){
		"P256":    func() (crypto.Signer, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) },
		"MLDSA44": func() (crypto.Signer, error) { return mldsa.GenerateKey(mldsa.MLDSA44()) },
	}
	for name, generate := range generators {
		key, err := generate()
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKIXPublicKey(key.Public())
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(root, name+".pem"), pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
