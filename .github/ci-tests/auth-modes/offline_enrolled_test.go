package commands

// Credential setup only. This uninstrumented fixture does not exercise or
// substitute for any production Agent or CLI assertion.
import (
	"crypto/sha256"
	"encoding/json"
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
