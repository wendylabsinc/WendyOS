package cloudconnect

import (
	"context"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

func TestRenewalCannotChangeCloudScope(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	auth := config.AuthConfig{CloudGRPC: "cloud.test:443", Certificates: []config.CertificateInfo{{OrganizationID: 42}}}
	if err := config.Save(&config.Config{Auth: []config.AuthConfig{auth}}); err != nil {
		t.Fatal(err)
	}
	called := false
	resolver := Resolver{Prepare: func(ctx context.Context, auth *config.AuthConfig) error {
		called = true
		auth.CloudGRPC = "other.test:443"
		return nil
	}}
	// No browse, inventory or dial callback is supplied. A changed login must be
	// refused before consulting the network, including for the same numeric org.
	_, err := resolver.Connect(context.Background(), cloudsession.Selector{Endpoint: auth.CloudGRPC, OrgID: 42, AssetID: 7})
	if !called || err == nil || !strings.Contains(err.Error(), "no login") {
		t.Fatalf("called=%v, err=%v", called, err)
	}
}
