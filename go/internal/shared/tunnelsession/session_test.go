package tunnelsession_test

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
)

func TestCarriedGenerationCannotAcquireAfterResume(t *testing.T) {
	var session tunnelsession.Session
	session.SetActive(true)
	defer session.SetActive(false)
	ctx := tunnelsession.Carry(t.Context(), session.Context(t.Context()))
	generation, ok := tunnelsession.FromContext(ctx)
	if !ok || generation.Closed() {
		t.Fatal("active scope was not carried")
	}
	auth := &config.AuthConfig{Name: "test"}
	features := generation.Features(auth, "asset", "identity")
	if generation.Features(auth, "asset", "identity") != features {
		t.Fatal("probe observation was not shared")
	}
	session.SetActive(false)
	session.SetActive(true)
	if !generation.Closed() {
		t.Fatal("paused scope reopened")
	}
	current, ok := tunnelsession.FromContext(session.Context(t.Context()))
	if !ok || current.Features(auth, "asset", "identity") == features {
		t.Fatal("probe observation crossed account boundary")
	}
	_, _, err := tunnelsession.Acquire(ctx, auth, "issuer", true, func(*config.AuthConfig, string) (*tunnelsession.Authorization, error) {
		t.Fatal("stale caller reached credential owner")
		return nil, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("old generation: %v", err)
	}
}

func TestCarryAppTunnelIdentityPreservesRequestLifetime(t *testing.T) {
	var session tunnelsession.Session
	session.SetActive(true)
	defer session.SetActive(false)
	device := certs.WendyIdentity{OrgID: 7, EntityType: certs.EntityAsset, EntityID: "42"}
	pin := cloudaccess.AppTunnelIdentity{Operator: "original", Device: &device}
	source, endSetup := context.WithCancel(pin.Context(session.Context(t.Context())))
	endSetup()
	request, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx := tunnelsession.Carry(request, source)
	if ctx.Err() != nil {
		t.Fatal("new request inherited setup cancellation")
	}
	if err := cloudaccess.RequireAppTunnelDevice(ctx, device); err != nil {
		t.Fatal(err)
	}
	other := device
	other.OrgID++
	if err := cloudaccess.RequireAppTunnelDevice(ctx, other); err == nil {
		t.Fatal("accepted the same asset ID from another organization")
	}
	if err := cloudaccess.RequireAppTunnelDevice(request, other); err != nil {
		t.Fatal("pin leaked into the parent request")
	}
	if err := cloudaccess.RequireAppTunnelOperator(ctx, nil); err == nil {
		t.Fatal("lost original operator")
	}
	cancel()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("ignored request cancellation")
	}
}
