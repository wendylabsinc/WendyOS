package cloudaccess

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

func TestRenewConnectionLoginKeepsRotatedTokenOnIssuanceFailure(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	t.Setenv("WENDY_SECRET_STORE", "file")
	const tenant = "11111111-1111-4111-8111-111111111111"
	session := func(name string) config.AuthConfig {
		return config.AuthConfig{
			Name: name, OAuthIssuer: "https://auth.example.invalid/" + name, RefreshToken: "before",
			Certificates: []config.CertificateInfo{{
				PemCertificate: name,
				PrincipalURI:   "spiffe://wendy.sh/tenant/" + tenant + "/operator/22222222-2222-4222-8222-222222222222",
			}},
		}
	}
	// Two issuers for one tenant. An exact match must win over the first
	// tenant match, even if the first one is the current context.
	cfg := &config.Config{CurrentContext: "current", Auth: []config.AuthConfig{session("current"), session("connection")}}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	failed := errors.New("issuance failed")
	err := RenewConnectionLogin(t.Context(), cfg.Auth[1].Certificates[0], func(_ context.Context, auth *config.AuthConfig) error {
		if auth.Name != "connection" {
			t.Fatalf("refreshed %q", auth.Name)
		}
		auth.RefreshToken = "after"
		return failed
	})
	if !errors.Is(err, failed) {
		t.Fatalf("renewal returned %v", err)
	}
	saved, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if saved.CurrentContext != "current" || saved.Auth[0].RefreshToken != "before" || saved.Auth[1].RefreshToken != "after" {
		t.Fatal("rotation was lost or a different session changed")
	}
	err = RenewExpiredLogin(t.Context(), "connection", "33333333-3333-4333-8333-333333333333", func(context.Context, *config.AuthConfig) error {
		t.Fatal("refreshed a different tenant")
		return nil
	})
	if err == nil {
		t.Fatal("cross-tenant login renewal succeeded")
	}
}
