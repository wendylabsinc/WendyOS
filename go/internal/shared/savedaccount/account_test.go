package savedaccount

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"testing"
)

func TestAccountPickerSelectsExactSavedContext(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	firstOrg := "11111111-1111-4111-8111-111111111111"
	secondOrg := "22222222-2222-4222-8222-222222222222"
	cfg := &config.Config{CurrentContext: "first", DefaultBuildHost: "build-host.local", Auth: []config.AuthConfig{
		{Name: "first", CloudGRPC: "cloud.test:443", Certificates: []config.CertificateInfo{{PrincipalURI: "spiffe://wendy.sh/tenant/" + firstOrg + "/operator/one"}}},
		{Name: "second", CloudGRPC: "cloud.test:443", Certificates: []config.CertificateInfo{{PrincipalURI: "spiffe://wendy.sh/tenant/" + secondOrg + "/operator/two"}}},
		{Name: "incomplete", CloudGRPC: "other.test:443"},
	}}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	config.SetOrganizationName("cloud.test:443", secondOrg, "Robotics Lab")
	mobile, err := TenantChoices()
	if err != nil || len(mobile) != 3 || mobile[1].OrganizationID != secondOrg || mobile[1].OrganizationName != "Robotics Lab" || mobile[2].OrganizationID != "" {
		t.Fatalf("mobile choices %v, %v", mobile, err)
	}
	choices, err := Choices()
	if err != nil {
		t.Fatal(err)
	}
	if len(choices) != 3 || !choices[0].Active || choices[1].OrganizationID != secondOrg || choices[1].OrganizationName != "Robotics Lab" {
		t.Fatalf("unexpected choices: %+v", choices)
	}
	for _, invalid := range []string{"cloud.test", secondOrg, "incomplete", "missing"} {
		if err := SelectCertified(invalid); err == nil {
			t.Fatalf("accepted %q", invalid)
		}
	}
	saved, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if saved.CurrentContext != "first" {
		t.Fatal("failed selection changed context")
	}
	if err := SelectCertified("second"); err != nil {
		t.Fatal(err)
	}
	saved, err = config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if saved.CurrentContext != "second" || saved.DefaultBuildHost != "build-host.local" || len(saved.Auth) != 3 {
		t.Fatal("selection changed unrelated configuration")
	}
}

func TestSelectPickedRechecksPrincipalAndReturnsRotatedRecord(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	t.Setenv("WENDY_SECRET_STORE", "file")
	const prefix = "spiffe://wendy.sh/tenant/11111111-1111-4111-8111-111111111111/operator/"
	saved := config.AuthConfig{Name: "picked", CloudGRPC: "cloud.example:443", Certificates: []config.CertificateInfo{{PrincipalURI: prefix + "one", PemCertificate: "new"}}}
	if err := config.Save(&config.Config{CurrentContext: "first", Auth: []config.AuthConfig{{Name: "first", CloudGRPC: "first.example:443"}, saved}}); err != nil {
		t.Fatal(err)
	}
	chosen := saved
	chosen.Certificates = []config.CertificateInfo{{PrincipalURI: prefix + "two", PemCertificate: "old"}}
	if _, err := SelectPicked(chosen); err == nil {
		t.Fatal("accepted a different principal in the same organization")
	}
	cfg, err := config.Load()
	if err != nil || cfg.CurrentContext != "first" {
		t.Fatalf("default changed after failed selection: %v", err)
	}
	chosen.Certificates[0].PrincipalURI = prefix + "one"
	got, err := SelectPicked(chosen)
	if err != nil || got.Certificates[0].PemCertificate != "new" {
		t.Fatalf("did not return the renewed record: %v", err)
	}
}
