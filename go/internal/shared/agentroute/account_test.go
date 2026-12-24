package agentroute

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

func TestAccountBoundary(t *testing.T) {
	cert := []config.CertificateInfo{{OrganizationID: 5}}
	cfg := &config.Config{CurrentContext: "second", Auth: []config.AuthConfig{
		{Name: "first", CloudGRPC: "one", Certificates: cert},
		{Name: "second", CloudGRPC: "two", Certificates: cert},
	}}
	renewErr := errors.New("renewal unavailable")
	calls := 0
	_, err := EnrolledAccount(t.Context(), cfg, nil, func(ctx context.Context, auth *config.AuthConfig) error {
		calls++
		if auth.Name != "second" {
			t.Fatal("wrong account")
		}
		return renewErr
	})
	if !errors.Is(err, renewErr) || calls != 1 {
		t.Fatal("renewal was not isolated")
	}
	forbidden := func(context.Context, *config.AuthConfig, string) (*grpcclient.AgentConnection, error) {
		t.Fatal("contacted another account")
		return nil, nil
	}
	target := cloudsession.Selector{Endpoint: "one", OrgID: 5, AssetID: 2}
	if _, err := Recording(t.Context(), &cfg.Auth[1], target, forbidden, forbidden); err == nil {
		t.Fatal("accepted wrong endpoint")
	}
}
func TestScopeClosePreventsRedial(t *testing.T) {
	var scope Scope
	auth := &config.AuthConfig{Name: "owner"}
	scope.Remember(auth, "selector", "verified")
	scope.Close()
	if _, err := scope.Lookup(t.Context(), auth, "selector"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	_, err := scope.Connect(t.Context(), auth, "verified", nil, func(context.Context) (*grpcclient.AgentConnection, error) {
		t.Fatal("dial after close")
		return nil, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
