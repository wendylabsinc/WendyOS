package lanprobe

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func TestLANIdentityRefusalStopsCandidateFallback(t *testing.T) {
	dev := models.LANDevice{Hostname: "camera.local", IPAddress: "192.0.2.2"}
	for _, refusal := range []error{certs.ErrExpectedDeviceIdentity, agentdial.ErrDeviceIdentityRefused} {
		calls := 0
		probe := Probe{Budget: func() time.Duration { return time.Second }, Address: func(_ context.Context, addr, key string) (bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error) {
			calls++
			if addr != "192.0.2.2:50051" || key != "camera.local" {
				t.Fatalf("dial %s under key %s", addr, key)
			}
			return false, nil, certs.WendyIdentity{}, refusal
		}}
		if _, err := probe.Resolve(context.Background(), dev); !errors.Is(err, refusal) || calls != 1 {
			t.Fatalf("%d attempts, got %v", calls, err)
		}
	}
}

func TestLANSuccessfulRetryReplacesAdvertisedIdentity(t *testing.T) {
	dev := models.LANDevice{Hostname: "camera.local", IPAddress: "192.0.2.2", PrincipalURI: "untrusted", TenantUUID: "untrusted", IsMTLS: true}
	probe := Probe{Budget: func() time.Duration { return time.Second }, Address: func(_ context.Context, addr, key string) (bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error) {
		if key != "camera.local" {
			t.Fatalf("key %q", key)
		}
		if addr == "192.0.2.2:50051" {
			return false, nil, certs.WendyIdentity{}, context.DeadlineExceeded
		}
		return false, &agentpb.GetAgentVersionResponse{Version: "1.0.0"}, certs.WendyIdentity{}, nil
	}}
	got, err := probe.Resolve(context.Background(), dev)
	if err != nil || got.AgentVersion != "1.0.0" || got.PrincipalURI != "" || got.TenantUUID != "" || got.IsMTLS {
		t.Fatalf("got %+v, err %v", got, err)
	}
}
