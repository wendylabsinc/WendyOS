package browserlogin

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

func TestInteractiveLoginSelectsOnlyOnMobile(t *testing.T) {
	for _, platform := range []string{"ios", "android", "darwin"} {
		hooks := nativeHooks(platform, nil)
		if (hooks.Saving != nil) != (platform != "darwin") {
			t.Errorf("unexpected account selection policy on %s", platform)
		}
	}
}

func TestInteractiveLoginSelectsSavedTenantWithoutChangingCLIPolicy(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	t.Setenv("WENDY_SECRET_STORE", "file")
	entry := func(realm string, tenant string) config.AuthConfig {
		return config.AuthConfig{
			CloudGRPC:    "cloud.example.invalid:443",
			OAuthIssuer:  "https://auth.example.invalid/realms/" + realm,
			Certificates: []config.CertificateInfo{{PrincipalURI: "spiffe://wendy.sh/tenant/" + tenant + "/operator/user"}},
		}
	}
	first := entry("one", "11111111-1111-1111-1111-111111111111")
	second := entry("two", "22222222-2222-2222-2222-222222222222")
	current := func() string {
		t.Helper()
		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		return cfg.CurrentContext
	}
	if err := saveSession(t.Context(), first, nil); err != nil {
		t.Fatal(err)
	}
	if err := saveSession(t.Context(), second, nil); err != nil {
		t.Fatal(err)
	}
	if got := current(); got != "default" {
		t.Fatalf("CLI changed active context to %q", got)
	}

	if err := config.Update(func(cfg *config.Config) (bool, error) {
		if len(cfg.Auth) != 2 {
			return false, errors.New("both sessions should coexist")
		}
		cfg.Auth[1].Name = "renamed"
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := saveSession(t.Context(), second, selectLogin); err != nil {
		t.Fatal(err)
	}
	if got := current(); got != "renamed" {
		t.Fatalf("expected reauthenticated context, got %q", got)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := saveSession(ctx, first, selectLogin); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled login: %v", err)
	}
	if got := current(); got != "renamed" {
		t.Fatalf("cancelled login changed context to %q", got)
	}
}

func TestInteractiveLoginCancelledBeforeLaunch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := Interactive(ctx, false, func(string) { t.Fatal("unexpected browser launch") })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled login: %v", err)
	}
}
