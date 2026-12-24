package commands

import (
	"context"

	"net"

	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

func TestNormalMeshForwardDispatchesRoutedLiteService(t *testing.T) {
	old := dialLiteMeshApp
	defer func() { dialLiteMeshApp = old }()
	selector := "mesh://11111111-1111-4111-8111-111111111111/33333333-3333-4333-8333-333333333333"
	target := &SelectedDevice{External: &models.ExternalDevice{ProviderKey: "wendy-lite", ConnectionInfo: map[string]string{"selector": selector}}}
	var called bool
	dialLiteMeshApp = func(_ context.Context, target string, port uint16) (net.Conn, error) {
		if target != selector || port != 28000 {
			t.Fatal("wrong Lite service", target, port)
		}
		called = true
		local, remote := net.Pipe()
		remote.Close()
		return local, nil
	}
	dial, label, err := meshAppForwardDialer(target, 28000)
	if err != nil || label != selector {
		t.Fatal(label, err)
	}
	flow, err := dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	flow.Close()
	if !called {
		t.Fatal("Lite forwarding did not use its declared native app path")
	}
}
