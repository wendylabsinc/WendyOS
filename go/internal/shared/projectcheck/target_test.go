package projectcheck

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func TestCachedVersionHonorsCancellation(t *testing.T) {
	conn := &grpcclient.AgentConnection{}
	conn.CacheAgentVersion(&agentpb.GetAgentVersionResponse{Version: "cached"})
	if v, err := AgentVersion(t.Context(), conn); err != nil || v.GetVersion() != "cached" {
		t.Fatalf("cached version: %v, %v", v, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := AgentVersion(ctx, conn); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled version query: %v", err)
	}
}

func TestNetworkMismatchCarriesTarget(t *testing.T) {
	cfg := &appconfig.AppConfig{AppID: "web", Entitlements: []appconfig.Entitlement{{Type: appconfig.EntitlementNetwork, Mode: "virtual"}}}
	_, err := NetworkModes(&agentpb.GetAgentVersionResponse{}, "selected", cfg)
	var mismatch *Mismatch
	if !errors.As(err, &mismatch) || mismatch.Target != "selected" || mismatch.Kind != RequiresVirtualNetworking {
		t.Fatalf("network mismatch: %v", err)
	}
}
