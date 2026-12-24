package commands

import (
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/savedaccount"
)

func TestMobileAccountSelectionIsExactAndPreservesOtherProfiles(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	tenant := "11111111-1111-4111-8111-111111111111"
	cfg := &config.Config{CurrentContext: "first", Auth: []config.AuthConfig{{Name: "first"}, {Name: "second", Certificates: []config.CertificateInfo{{PrincipalURI: "spiffe://wendy.sh/tenant/" + tenant + "/operator/two"}}}}}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if err := savedaccount.SelectMobile("second", tenant); err != nil {
		t.Fatal(err)
	}
	current, err := config.Load()
	if err != nil || current.CurrentContext != "second" || len(current.Auth) != 2 {
		t.Fatalf("selection: %+v %v", current, err)
	}
	if err := savedaccount.SelectMobile("first", tenant); err == nil {
		t.Fatal("silently selected an account outside this tenant")
	}
	current, _ = config.Load()
	if current.CurrentContext != "second" {
		t.Fatal("failed selection changed context")
	}
}
