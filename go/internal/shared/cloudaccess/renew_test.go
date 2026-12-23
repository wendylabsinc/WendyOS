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
	id := *cfg.Auth[1].ConnectionCertificate().LoginIdentity
	id.Organization = "33333333-3333-4333-8333-333333333333"
	err = RenewExpiredLogin(t.Context(), id, func(context.Context, *config.AuthConfig) error {
		t.Fatal("refreshed a different tenant")
		return nil
	})
	if err == nil {
		t.Fatal("cross-tenant login renewal succeeded")
	}
}

func TestRenewConnectionLoginTracksIssuerAcrossRotation(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	t.Setenv("WENDY_SECRET_STORE", "file")
	const principal = "spiffe://wendy.sh/tenant/11111111-1111-4111-8111-111111111111/operator/alice"
	session := func(name string) config.AuthConfig {
		return config.AuthConfig{
			Name: name, CloudGRPC: "cloud.example:443",
			OAuthIssuer: "https://auth.example/" + name, RefreshToken: name,
			Certificates: []config.CertificateInfo{{PemCertificate: name, PrincipalURI: principal}},
		}
	}
	a, b := session("a"), session("b")
	original := b.ConnectionCertificate()
	bare := b.Certificates[0]
	never := func(_ context.Context, auth *config.AuthConfig) error {
		t.Fatalf("unexpected refresh of %q", auth.Name)
		return nil
	}
	save := func(next config.AuthConfig) {
		t.Helper()
		if err := config.Save(&config.Config{CurrentContext: "a", Auth: []config.AuthConfig{a, next}}); err != nil {
			t.Fatal(err)
		}
	}
	b.Certificates[0].PemCertificate = "rotated"
	save(b)
	called := false
	err := RenewConnectionLogin(t.Context(), original, func(_ context.Context, auth *config.AuthConfig) error {
		if auth.Name != "b" || auth.RefreshToken != "b" || auth.Certificates[0].PemCertificate != "rotated" {
			t.Fatalf("wrong session %q", auth.Name)
		}
		called = true
		return nil
	})
	if err != nil || !called {
		t.Fatalf("rotated login: called=%t, err=%v", called, err)
	}
	if err := RenewConnectionLogin(t.Context(), bare, never); err == nil {
		t.Fatal("accepted unmatched certificate")
	}
	for name, replace := range map[string]func(*config.AuthConfig){
		"issuer":          func(a *config.AuthConfig) { a.OAuthIssuer = "https://other.example" },
		"endpoint":        func(a *config.AuthConfig) { a.CloudGRPC = "other.example:443" },
		"dashboard":       func(a *config.AuthConfig) { a.CloudDashboard = "https://dashboard.example" },
		"service account": func(a *config.AuthConfig) { a.ServiceAccount = "service" },
		"operator":        func(a *config.AuthConfig) { a.Certificates[0].PrincipalURI = principal + "-other" },
	} {
		t.Run(name, func(t *testing.T) {
			next := session("b")
			replace(&next)
			save(next)
			if err := RenewConnectionLogin(t.Context(), original, never); err == nil {
				t.Fatal("accepted replacement under same name")
			}
		})
	}
	dup := session("b")
	dup.Certificates[0].PemCertificate = "a"
	save(dup)
	if err := RenewConnectionLogin(t.Context(), a.Certificates[0], never); err == nil {
		t.Fatal("accepted ambiguous certificate")
	}
}
