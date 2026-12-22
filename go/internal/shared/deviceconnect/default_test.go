package deviceconnect

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
)

func TestNativeSelectorsNeverFallThroughToDNS(t *testing.T) {
	t.Setenv("WENDY_AGENT_SOCKET", "")
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	tr := New(nil)
	tr.DialDirect = func(context.Context, string) (*grpcclient.AgentConnection, error) {
		t.Fatal("unexpected direct dial")
		return nil, nil
	}
	for _, name := range []string{"private-alias/invalid", "wendy-lite:ble:", "cloud://host/no-asset", "mesh://invalid", "vm:", "vm:lab", "simulator"} {
		if conn, lite, err := tr.ConnectTarget(context.Background(), name); err == nil || conn != nil || lite != nil {
			t.Errorf("accepted unavailable selector %q", name)
		}
	}
}

func TestNativeSimulatorUnderstandsLiteAndAgentRoutes(t *testing.T) {
	t.Setenv("WENDY_AGENT_SOCKET", "")
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	agent := &grpcclient.AgentConnection{}
	tr := New(func(_ context.Context, name string) (*agentroute.Selection, error) {
		switch name {
		case "board":
			return &agentroute.Selection{Lite: &models.ExternalDevice{DisplayName: "board"}}, nil
		case "sim":
			return &agentroute.Selection{Agent: agent}, nil
		default:
			t.Fatalf("unexpected simulator %s", name)
			return nil, nil
		}
	})
	tr.DialLite = nil // Agent-only requests must not open a deferred Lite channel.
	if conn, err := tr.ConnectAgent(context.Background(), "vm:board"); conn != nil || err == nil {
		t.Fatal("Lite target accepted as agent")
	}
	if conn, err := tr.ConnectAgent(context.Background(), "sim"); err != nil || conn != agent {
		t.Fatalf("default simulator: %v", err)
	}
}

func TestNativePinReadFailurePreventsAnyDial(t *testing.T) {
	t.Setenv("WENDY_AGENT_SOCKET", "")
	var session tunnelsession.Session
	session.SetActive(true)
	defer session.SetActive(false)
	denied := errors.New("credential store locked")
	tr := Transport{Pinned: func(address string) (bool, error) {
		if address != "camera.local:50051" {
			t.Fatalf("pin address %q", address)
		}
		return false, denied
	}}
	if conn, err := tr.ConnectAgent(session.Context(context.Background()), "camera.local"); conn != nil || !errors.Is(err, denied) {
		t.Fatalf("got %v, want pin error", err)
	}
}

func TestNativeTunnelSuppressesLANShortcut(t *testing.T) {
	t.Setenv("WENDY_AGENT_SOCKET", "")
	expected := &grpcclient.AgentConnection{}
	tr := Transport{DialNamed: func(ctx context.Context, _ string) (*grpcclient.AgentConnection, *models.ExternalDevice, bool, error) {
		if !tunnelsession.TunnelOnly(ctx) {
			t.Fatal("missing tunnel-only policy")
		}
		return expected, nil, true, nil
	}}
	if conn, err := tr.ConnectTunnel(context.Background(), "some-device"); err != nil || conn != expected {
		t.Fatalf("tunnel: %v", err)
	}
}
