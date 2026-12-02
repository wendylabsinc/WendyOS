//go:build linux

package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"go.uber.org/zap"
)

type failingSharingCleanup struct {
	err   error
	calls int
}

func (c *failingSharingCleanup) Close() error {
	c.calls++
	return c.err
}

func TestMeshSharingDeactivateRetainsCleanupFailure(t *testing.T) {
	want := errors.New("resolver restore failed")
	cleanup := &failingSharingCleanup{err: want}
	m := &meshSharingManager{}
	if err := m.closeController(cleanup); !errors.Is(err, want) {
		t.Fatal(err)
	}
	if err := m.Deactivate(); !errors.Is(err, want) {
		t.Fatalf("reset could ignore failed cleanup: %v", err)
	}
	if m.pendingCleanup != cleanup || m.state.State != "error" {
		t.Fatalf("lost failed cleanup owner/state: %+v", m.state)
	}
	// Re-enabling mesh must not replace the pending owner with a new node.
	m.Activate(context.Background(), nil)
	if m.done != nil || m.pendingCleanup != cleanup || cleanup.calls != 3 {
		t.Fatal("activation bypassed pending cleanup")
	}
	cleanup.err = nil
	if err := m.Deactivate(); err != nil {
		t.Fatal(err)
	}
	if m.pendingCleanup != nil || m.state.State != "" {
		t.Fatal("successful retry did not clear cleanup error")
	}
	if err := m.Deactivate(); err != nil || cleanup.calls != 4 {
		t.Fatalf("completed cleanup was not idempotent: calls=%d err=%v", cleanup.calls, err)
	}
}

func TestMeshParticipationDoesNotStartInternetSharing(t *testing.T) {
	m := &meshSharingManager{path: filepath.Join(t.TempDir(), "nan-mesh.json"), logger: zap.NewNop()}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// A mesh node without credentials cannot create a Linux sharing policy.
	// The absent config still enables participation, so this catches an
	// attempt to start the sharing controller without an opt-in.
	m.run(ctx, &localmesh.Node{})
	if state := m.Status(); state.State != "disabled" || m.pendingCleanup != nil {
		t.Fatalf("participation without Internet sharing opt-in: %+v", state)
	}
}

func TestMeshSharingNotifiesWhenRoamingBecomesReady(t *testing.T) {
	notifications := 0
	m := &meshSharingManager{onRoamingReady: func() { notifications++ }}
	for _, step := range []struct {
		state, gateway string
		want           int
	}{
		{"offline", "gateway-a", 0}, // A selected gateway can still be negotiating.
		{"error", "gateway-a", 0},
		{"roaming", "gateway-a", 1},
		{"roaming", "gateway-a", 1},
		{"roaming", "gateway-b", 2},
		{"offline", "gateway-b", 2},
		{"roaming", "gateway-b", 3},
	} {
		m.setState(services.LocalMeshRuntimeStatus{State: step.state, GatewayPrincipal: step.gateway})
		if notifications != step.want {
			t.Fatalf("state %q, gateway %q: got %d notifications, want %d", step.state, step.gateway, notifications, step.want)
		}
	}
}
