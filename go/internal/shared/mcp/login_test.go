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
			// Both organizations are served by the same Cloud and issuer.
			// Use the saved tenant identity to find the final context name.
			added := session("acme", browserlogin.DefaultProdCloudGRPC, now.Add(time.Hour))
			other := session("previous", added.CloudGRPC, now.Add(time.Hour))
			other.Certificates[0].PrincipalURI = "spiffe://wendy.sh/tenant/11111111-1111-4111-8111-111111111111/operator/33333333-3333-4333-8333-333333333333"
			added.Certificates[0].PrincipalURI = "spiffe://wendy.sh/tenant/22222222-2222-4222-8222-222222222222/operator/33333333-3333-4333-8333-333333333333"
			cfg := &config.Config{CurrentContext: other.Name, Auth: []config.AuthConfig{other, added}}
			incoming := added
			incoming.Name = ""
			adoptLogin(platform, cfg, incoming)
			if cfg.CurrentContext != added.Name {
				t.Fatalf("current context = %q, want %q", cfg.CurrentContext, added.Name)
			}
		})
	}
}
