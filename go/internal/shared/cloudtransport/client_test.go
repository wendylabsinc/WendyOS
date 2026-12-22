package cloudtransport

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func TestRejectInvalidCloudSelectionBeforeDial(t *testing.T) {
	auth := &config.AuthConfig{Certificates: []config.CertificateInfo{{OrganizationID: 7}}}
	legacy := &cloudpb.Asset{Id: 42}
	lite := accountops.LiteOS
	for _, test := range []struct {
		name  string
		auth  *config.AuthConfig
		asset Asset
	}{
		{"missing login", nil, Asset{Legacy: legacy}},
		{"missing identity", new(config.AuthConfig), Asset{Legacy: legacy}},
		{"missing asset", auth, Asset{}},
		{"ambiguous asset", auth, Asset{Legacy: legacy, V2: &cloudpbv2.Asset{Id: "other"}}},
		{"Lite has no agent", auth, Asset{V2: &cloudpbv2.Asset{Id: "lite", OsType: &lite}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := tunnelsession.RequireTunnel(context.Background())
			client := Client{DialTunnel: func(context.Context, *config.AuthConfig, Asset, string) (*grpcclient.AgentConnection, error) {
				t.Fatal("invalid selection reached relay")
				return nil, nil
			}}
			if conn, err := client.Connect(ctx, test.auth, test.asset, ""); conn != nil || err == nil {
				t.Fatalf("Connect() = %v, %v", conn, err)
			}
			if conn, err := client.DialRelay(ctx, test.auth, test.asset, ""); conn != nil || err == nil {
				t.Fatalf("DialRelay() = %v, %v", conn, err)
			}
		})
	}
}

func TestRequiredTunnelSkipsLocalProbeAndPreservesSelection(t *testing.T) {
	ctx := tunnelsession.RequireTunnel(context.Background())
	auth := &config.AuthConfig{Certificates: []config.CertificateInfo{{OrganizationID: 7}}}
	want := Asset{Legacy: &cloudpb.Asset{Id: 42}}
	reached := errors.New("reached test broker")
	client := Client{
		Candidates: func(context.Context, Asset, certs.WendyIdentity) []string {
			t.Error("tunnel-only request probed the LAN")
			return nil
		},
		DialTunnel: func(_ context.Context, selected *config.AuthConfig, got Asset, url string) (*grpcclient.AgentConnection, error) {
			if selected != auth || got != want || url != "broker.test" {
				t.Error("selection changed")
			}
			return nil, reached
		},
	}
	if conn, err := client.Connect(ctx, auth, want, "broker.test"); conn != nil || !errors.Is(err, reached) {
		t.Fatalf("Connect() = %v, %v", conn, err)
	}
}

func TestExpiredLoginLeavesRecoveryToHost(t *testing.T) {
	client := Client{Prepare: func(context.Context, *config.AuthConfig) error {
		return cloudaccess.ErrCertExpired
	}}
	held := &config.AuthConfig{Certificates: []config.CertificateInfo{{OrganizationID: 7}}}
	if current, err := client.CurrentLogin(context.Background(), held); current != nil || err != cloudaccess.ErrCertExpired {
		t.Fatalf("native expiration should preserve the typed error only, got %v, %v", current, err)
	}
	client.ExpiredLoginHint = "sign in again"
	if current, err := client.CurrentLogin(context.Background(), held); current != nil || !errors.Is(err, cloudaccess.ErrCertExpired) || err.Error() != cloudaccess.ErrCertExpired.Error()+"; sign in again" {
		t.Fatalf("caller guidance with wrapped expiration expected, got %v, %v", current, err)
	}
}
