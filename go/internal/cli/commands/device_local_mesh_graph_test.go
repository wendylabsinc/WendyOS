package commands

import (
	"bytes"
	"context"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestTopologyGraphParallelCarriers(t *testing.T) {
	snapshot := &pb.LocalMeshTopology{
		SelfPrincipal: "robot", SelfDeviceId: "r",
		Peers: []*pb.LocalMeshPeerLink{
			{Principal: "operator", DeviceId: "1", Transport: "infrastructure-wifi"},
			{Principal: "operator", DeviceId: "2", Transport: "ethernet"},
			{Principal: "operator", DeviceId: "1", Transport: "ble"},
		},
		Announcements: []*pb.LocalMeshAnnouncement{
			{Principal: "robot", DeviceId: "r", Name: "rover"},
			{Principal: "operator", DeviceId: "1", Name: "camera", Platform: "Lite"},
			{Principal: "operator", DeviceId: "2", Name: "console", Platform: "WendyOS"},
			{Principal: "remote", DeviceId: "x", Name: "indirect"},
		},
		Routes: []*pb.LocalMeshRoute{{OriginPrincipal: "remote"}},
	}
	name, peers := topologyNodes(snapshot, topologyReporter{platform: "wendyos", fallback: "192.0.2.1"})
	if name != "rover\nWendyOS" || !reflect.DeepEqual(peers, []topologyPeer{
		{"camera\nLite", []string{"BLE", "Wi-Fi"}}, {"console\nWendyOS", []string{"Ethernet"}},
	}) {
		t.Fatalf("unexpected graph nodes %q %+v", name, peers)
	}
	r := lipgloss.NewRenderer(io.Discard)
	r.SetColorProfile(termenv.Ascii)
	plain := renderTopologyGraph(r, 80, name, peers)
	want := `╭────────╮         ╔══════════╗            ╭─────────╮
│ camera ├─ BLE ───╢  rover   ╟─ Ethernet ─┤ console │
│  Lite  ├─ Wi-Fi ─╢ WendyOS  ║            │ WendyOS │
╰────────╯         ╚══════════╝            ╰─────────╯`
	if plain != want {
		t.Fatalf("unexpected graph:\n%s", plain)
	}
	r.SetColorProfile(termenv.TrueColor)
	colored := renderTopologyGraph(r, 80, name, peers)
	if colored == plain || ansi.Strip(colored) != plain {
		t.Fatalf("terminal styling altered the graph:\n%q", colored)
	}
}

func TestTopologyGraphHumanCommands(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("CLICOLOR_FORCE", "1")
	oldRead, oldResolve, oldJSON := readLocalOperatorTopology, resolveLocalMeshTopologyTarget, jsonOutput
	t.Cleanup(func() {
		readLocalOperatorTopology, resolveLocalMeshTopologyTarget, jsonOutput = oldRead, oldResolve, oldJSON
	})
	jsonOutput = false
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	readLocalOperatorTopology = func(context.Context) (*pb.LocalMeshTopology, error) { return operatorTopologyFixture(t), nil }
	resolveLocalMeshTopologyTarget = func(context.Context, ...resolveOption) (*SelectedDevice, error) {
		return &SelectedDevice{External: &models.ExternalDevice{ID: "wendy-lite:physical", ConnectionInfo: map[string]string{"hostname": "sensor.local"}}, Provider: &liteTopologyFixtureProvider{}}, nil
	}
	for _, tc := range []struct {
		args                       []string
		hostname, platform, detail string
	}{
		{[]string{"topology"}, "sensor.local", "Lite", "No direct peers observed."},
		{[]string{"topology", "--local-cli"}, hostname, "Wendy CLI", "BLE"},
	} {
		cmd := newNetCmd()
		cmd.SetArgs(tc.args)
		var out bytes.Buffer
		cmd.SetOut(&out)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		_, graph, ok := strings.Cut(out.String(), "Use --json for peer, route and proof details.\n\nDirect connections\n")
		if !ok || !strings.Contains(graph, tc.hostname) || !strings.Contains(graph, tc.platform) || strings.Contains(graph, "reporter") || !strings.Contains(graph, tc.detail) || strings.Contains(graph, "\x1b") {
			t.Fatalf("%v produced:\n%s", tc.args, out.String())
		}
	}
}

func TestTopologyGraphNarrowTerminal(t *testing.T) {
	r := lipgloss.NewRenderer(io.Discard)
	p := topologyPeer{"カメラ-long-device-id\nLite", []string{"BLE", "Ethernet", "Wi-Fi Aware"}}
	graph := renderTopologyGraph(r, 40, "a-computer-with-a-long-hostname.local\nWendy CLI", []topologyPeer{p, p, p, p})
	if !strings.Contains(graph, "1  Ethernet") || !strings.Contains(graph, "2  Wi-Fi Aware") ||
		strings.Count(graph, "─ 1 ") != 4 || strings.Count(graph, "─ 2 ") != 4 {
		t.Fatalf("narrow graph lost carrier labels:\n%s", graph)
	}
	for _, line := range strings.Split(graph, "\n") {
		if lipgloss.Width(line) > 40 {
			t.Errorf("line wraps at 40 columns: %q", line)
		}
	}
}

func TestTopologyGraphFitsSmallTerminal(t *testing.T) {
	r := lipgloss.NewRenderer(io.Discard)
	peer := topologyPeer{"camera\nLite", []string{"BLE", strings.Repeat("x", 40)}}
	graph := renderTopologyGraph(r, 25, "athabasca\nWendy CLI", []topologyPeer{peer, peer})
	for _, line := range strings.Split(graph, "\n") {
		if lipgloss.Width(line) > 25 {
			t.Fatalf("graph wraps on a 25-column terminal: %q", line)
		}
	}
	if strings.Count(graph, "╟") != 4 {
		t.Fatalf("missing links: %s", graph)
	}
}

func TestTopologyGraphFitsEveryTerminalWidth(t *testing.T) {
	r := lipgloss.NewRenderer(io.Discard)
	camera := topologyPeer{"カメラ\nLite", []string{"BLE", "Wi-Fi"}}
	console := topologyPeer{"console\nWendyOS", []string{"Ethernet"}}
	for width := 19; width <= 120; width++ {
		for _, peers := range [][]topologyPeer{{camera}, {camera, console, camera}} {
			graph := renderTopologyGraph(r, width, "athabasca\nWendy CLI", peers)
			for _, line := range strings.Split(graph, "\n") {
				if lipgloss.Width(line) > width {
					t.Fatalf("graph wraps on a %d-column terminal: %q\n%s", width, line, graph)
				}
			}
		}
	}
}
