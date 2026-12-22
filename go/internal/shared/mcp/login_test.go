package mcp

import (
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/browserlogin"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// auth_login is how an agent recovers from AUTH_REQUIRED. When cloud tools
// could not use the current session, the new one becomes current; a usable
// current session stays current, as after `wendy auth login`.
func TestAdoptLogin(t *testing.T) {
	now := time.Now()
	session := func(name, grpc string, notAfter time.Time) config.AuthConfig {
		return config.AuthConfig{
			Name:         name,
			CloudGRPC:    grpc,
			Certificates: []config.CertificateInfo{{PemCertificate: authTestCertPEM(t, notAfter)}},
		}
	}
	added := session("acme", browserlogin.DefaultProdCloudGRPC, now.Add(time.Hour))
	for _, tc := range []struct {
		name    string
		current string
		other   config.AuthConfig
		want    string
	}{
		{name: "usable current session stays", current: "dev", other: session("dev", browserlogin.DefaultDevCloudGRPC, now.Add(time.Hour)), want: "dev"},
		{name: "expired current session is replaced", current: "dev", other: session("dev", browserlogin.DefaultDevCloudGRPC, now.Add(-time.Hour)), want: "acme"},
		{name: "no current session among several", current: "", other: session("dev", browserlogin.DefaultDevCloudGRPC, now.Add(time.Hour)), want: "acme"},
		{name: "current context names a removed session", current: "gone", other: session("dev", browserlogin.DefaultDevCloudGRPC, now.Add(time.Hour)), want: "acme"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{CurrentContext: tc.current, Auth: []config.AuthConfig{tc.other, added}}
			adoptLogin("darwin", cfg, added)
			if cfg.CurrentContext != tc.want {
				t.Fatalf("current context = %q, want %q", cfg.CurrentContext, tc.want)
			}
		})
	}

	for _, platform := range []string{"ios", "android"} {
		t.Run(platform, func(t *testing.T) {
			cfg := &config.Config{CurrentContext: "dev", Auth: []config.AuthConfig{
				session("dev", browserlogin.DefaultDevCloudGRPC, now.Add(time.Hour)), added,
			}}
			adoptLogin(platform, cfg, added)
			if cfg.CurrentContext != added.Name {
				t.Fatalf("current context = %q, want %q", cfg.CurrentContext, added.Name)
			}
		})
	}
}
