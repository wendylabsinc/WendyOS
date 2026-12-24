package cloudaccess

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

func TestDiscoveryBoundsReissueAfterPersistedRotation(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	t.Setenv("WENDY_SECRET_STORE", "file")
	oldNow, oldExpiry := TimeNowFn, LeafNotAfterFn
	t.Cleanup(func() { TimeNowFn, LeafNotAfterFn = oldNow, oldExpiry })
	now := time.Now()
	TimeNowFn = func() time.Time { return now }
	LeafNotAfterFn = func(string) (time.Time, error) { return now.Add(-time.Hour), nil }
	auth := config.AuthConfig{Name: "mobile", OAuthIssuer: "https://auth.example.invalid", RefreshToken: "initial", Certificates: []config.CertificateInfo{{PemCertificate: "expired"}}}
	save := func() {
		t.Helper()
		if err := config.Save(&config.Config{CurrentContext: auth.Name, Auth: []config.AuthConfig{auth}}); err != nil {
			t.Fatal(err)
		}
	}
	save()
	failed := errors.New("certificate service unavailable")
	refused := SignInRefused(errors.New("invalid grant"))
	attempts := 0
	retries := make(discoveryFailures)
	scan := func(want error, count int) {
		t.Helper()
		snapshot := auth
		err := retries.prepare(t.Context(), &snapshot, func(_ context.Context, a *config.AuthConfig) error {
			attempts++
			switch attempts {
			case 1:
				a.RefreshToken = "rotated"
				return failed
			case 2:
				token, err := a.OAuthRefreshToken()
				if err != nil || token != "rotated" {
					t.Fatal("next attempt did not use persisted rotation")
				}
				return failed
			case 3:
				return refused
			default:
				return nil
			}
		})
		if !errors.Is(err, want) || attempts != count {
			t.Fatalf("attempts %d, err %v, want %d, %v", attempts, err, count, want)
		}
	}
	scan(failed, 1)
	now = now.Add(30 * time.Second)
	scan(failed, 1)
	now = now.Add(30 * time.Second)
	scan(failed, 2)
	now = now.Add(time.Minute)
	scan(failed, 2)
	now = now.Add(time.Minute)
	scan(refused, 3)
	now = now.Add(24 * time.Hour)
	scan(refused, 3)
	auth.RefreshToken = "replacement"
	save()
	scan(nil, 4)
}
