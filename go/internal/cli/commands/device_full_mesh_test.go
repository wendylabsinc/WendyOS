package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshtopology"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	agent "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

const (
	fullEntry  = "spiffe://wendy.sh/tenant/5c9e14bb-49c0-4178-9cc5-493a151f9885/device/00000000-0000-4000-8000-000000000001"
	fullPeerID = "00000000-0000-4000-8000-000000000002"
)

func fullFrames(t *testing.T) []*pb.TopologyFrame {
	t.Helper()
	a, err := meshid.DeviceFromPrincipal(fullEntry)
	if err != nil {
		t.Fatal(err)
	}
	b, err := meshid.ParseDevice(a.Tenant(), fullPeerID)
	if err != nil {
		t.Fatal(err)
	}
	g := meshtopology.Graph{
		Tenant: a.Tenant(), Partial: true,
		Details: map[meshid.Device]meshtopology.Detail{
			a: {Name: "one", Platform: "wendyos"},
			b: {Name: "two", Platform: "wendy-lite", CPUArchitecture: "riscv", Caps: []string{"gpu"}},
		},
		Reports: map[meshid.Device]meshtopology.Report{
			a: {Links: []meshtopology.Link{{ID: 1, Peer: b, Transport: "ethernet", Cost: 64}}},
			b: {Status: meshtopology.Stale, StaleAge: 3},
		},
	}
	encoder := meshtopology.NewEncoder(g.Tenant, meshid.Device{}, true)
	frame := func() *pb.TopologyFrame {
		f, err := encoder.Encode(g)
		if err != nil || f == nil {
			t.Fatalf("encode: %v", err)
		}
		return f
	}
	first := frame()
	g.Reports[a].Links[0].Cost = 87
	second := frame()
	g.Reports = map[meshid.Device]meshtopology.Report{b: {}}
	g.Details[b] = meshtopology.Detail{Name: "new", Platform: "wendy-lite"}
	g.Partial = false
	encoder = meshtopology.NewEncoder(g.Tenant, meshid.Device{}, true)
	return []*pb.TopologyFrame{first, second, frame()}
}

type fullTestAgent struct {
	agent.UnimplementedWendyMeshTopologyServiceServer
	frames []*pb.TopologyFrame
}

func (s fullTestAgent) GetFullLocalMeshTopology(ctx context.Context, _ *pb.GetFullLocalMeshTopologyRequest) (*pb.TopologyFrame, error) {
	if _, ok := ctx.Deadline(); !ok {
		return nil, status.Error(codes.InvalidArgument, "no deadline")
	}
	return s.frames[0], nil
}

func (s fullTestAgent) WatchFullLocalMeshTopology(_ *pb.WatchFullLocalMeshTopologyRequest, stream grpc.ServerStreamingServer[pb.TopologyFrame]) error {
	for _, f := range s.frames {
		if err := stream.Send(f); err != nil {
			return err
		}
	}
	return nil
}

func fullAgentTarget(t *testing.T, verified bool, frames []*pb.TopologyFrame) *SelectedDevice {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	agent.RegisterWendyMeshTopologyServiceServer(server, fullTestAgent{frames: frames})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///entry", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	identity, err := certs.ParsePrincipal(fullEntry)
	if err != nil {
		t.Fatal(err)
	}
	old := observedLocalMeshTopologyIdentity
	t.Cleanup(func() { observedLocalMeshTopologyIdentity = old })
	observedLocalMeshTopologyIdentity = func(*grpcclient.AgentConnection) (certs.WendyIdentity, bool) { return identity, verified }
	return &SelectedDevice{Agent: &grpcclient.AgentConnection{Conn: conn}}
}

func executeFull(t *testing.T, target *SelectedDevice, asJSON bool, args ...string) (string, error) {
	t.Helper()
	old, oldJSON := resolveLocalMeshTopologyTarget, jsonOutput
	defer func() { resolveLocalMeshTopologyTarget, jsonOutput = old, oldJSON }()
	jsonOutput = asJSON
	resolveLocalMeshTopologyTarget = func(ctx context.Context, options ...resolveOption) (*SelectedDevice, error) {
		if target == nil {
			t.Fatal("unexpected device selection")
		}
		cfg := resolveConfig{}
		for _, opt := range options {
			opt(&cfg)
		}
		if !cfg.readOnlyMonitoring || !cfg.suppressUpdateCheck {
			t.Fatal("selection was not read-only")
		}
		return target, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := newNetCmd()
	cmd.SetArgs(append([]string{"topology"}, args...))
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.ExecuteContext(ctx)
	return out.String(), err
}

func TestFullMeshAgentSnapshot(t *testing.T) {
	out, err := executeFull(t, fullAgentTarget(t, true, fullFrames(t)), false, "--full")
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"2 nodes", "partial coverage", "one  [WendyOS, current]", "→ two  Ethernet  cost 64", "two  [Lite, stale for 3s"} {
		if !strings.Contains(out, part) {
			t.Fatalf("missing %q in %q", part, out)
		}
	}
}

func TestFullMeshAgentWatchReconstructsDeltaAndReplacesGraph(t *testing.T) {
	out, err := executeFull(t, fullAgentTarget(t, true, fullFrames(t)), true, "--full", "--watch")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected one graph per frame: %s", out)
	}
	for i, line := range lines {
		var g struct {
			Nodes    []topologyNode
			Partial  bool
			TenantID string
		}
		if err := json.Unmarshal([]byte(line), &g); err != nil {
			t.Fatal(err)
		}
		if g.TenantID == "" {
			t.Fatal("missing tenant")
		}
		if i == 2 {
			if g.Partial || len(g.Nodes) != 1 || g.Nodes[0].Name != "new" || len(g.Nodes[0].Caps) != 0 {
				t.Fatalf("old state survived handoff: %s", line)
			}
			continue
		}
		if !g.Partial || len(g.Nodes) != 2 || g.Nodes[0].Principal != fullEntry || g.Nodes[1].Name != "two" || !slices.Equal(g.Nodes[1].Caps, []string{"gpu"}) {
			t.Fatalf("incomplete metadata: %s", line)
		}
		links := g.Nodes[0].Links
		if len(links) != 1 || links[0].Peer != fullPeerID || links[0].Cost != []uint16{64, 87}[i] {
			t.Fatalf("unexpected links: %s", line)
		}
	}
}

func TestFullMeshRejectedFrames(t *testing.T) {
	for _, kind := range []string{"unverified", "wrong tenant", "incomplete", "out of order"} {
		t.Run(kind, func(t *testing.T) {
			frames := fullFrames(t)
			switch kind {
			case "wrong tenant":
				frames[0].Directory.TenantUuid[0] ^= 1
			case "incomplete":
				frames[0].Snapshot = pb.TopologyFrame_SNAPSHOT_BEGIN
				frames = frames[:1]
			case "out of order":
				frames = frames[1:]
			}
			out, err := executeFull(t, fullAgentTarget(t, kind != "unverified", frames), true, "--full", "--watch")
			if err == nil || out != "" {
				t.Fatalf("accepted invalid graph: err=%v output=%s", err, out)
			}
		})
	}
}

type fullLiteProvider struct {
	providers.DeviceProvider
	frames []*pb.TopologyFrame
	calls  []bool
}

func (p *fullLiteProvider) FullNetTopology(ctx context.Context, d models.ExternalDevice, watch bool, send func(meshid.Tenant, *pb.TopologyFrame) error) error {
	p.calls = append(p.calls, watch)
	if d.ConnectionInfo["type"] != "Cloud" {
		return status.Error(codes.InvalidArgument, "wrong device")
	}
	device, err := meshid.DeviceFromPrincipal(fullEntry)
	if err != nil {
		return err
	}
	for _, f := range p.frames {
		if err := send(device.Tenant(), f); err != nil {
			return err
		}
	}
	return nil
}

func TestFullMeshLiteChunkFallback(t *testing.T) {
	frames := fullFrames(t)
	begin := proto.CloneOf(frames[0])
	begin.Snapshot = pb.TopologyFrame_SNAPSHOT_BEGIN
	end := &pb.TopologyFrame{Snapshot: pb.TopologyFrame_SNAPSHOT_END, Rows: begin.Rows, StaleAge: begin.StaleAge}
	begin.Rows = nil
	begin.StaleAge = nil
	p := &fullLiteProvider{frames: []*pb.TopologyFrame{begin, end, frames[1]}}
	target := &SelectedDevice{External: &models.ExternalDevice{ProviderKey: "wendy-lite", ConnectionInfo: map[string]string{"type": "Cloud"}}, Provider: p}
	out, err := executeFull(t, target, true, "--full")
	if err != nil || !slices.Equal(p.calls, []bool{false}) || !json.Valid([]byte(out)) || !strings.Contains(out, `"cost":64`) {
		t.Fatalf("calls=%v, err=%v, output=%s", p.calls, err, out)
	}
}

func TestFullMeshFlagConflicts(t *testing.T) {
	for _, args := range [][]string{{"--watch"}, {"--full", "--observation"}, {"--full", "--local-cli"}} {
		if _, err := executeFull(t, nil, true, args...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

// A Lite entry can lose its upstream half way through a chunked graph.
// The first complete graph from its new collector supersedes those chunks.
func TestFullMeshLiteWatchResumesInterruptedSnapshot(t *testing.T) {
	frames := fullFrames(t)
	begin := proto.CloneOf(frames[0])
	begin.Snapshot = pb.TopologyFrame_SNAPSHOT_BEGIN
	begin.Rows = nil
	p := &fullLiteProvider{frames: []*pb.TopologyFrame{frames[0], begin, frames[2]}}
	target := &SelectedDevice{External: &models.ExternalDevice{ProviderKey: "wendy-lite", ConnectionInfo: map[string]string{"type": "Cloud"}}, Provider: p}
	out, err := executeFull(t, target, true, "--full", "--watch")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if err != nil || len(lines) != 2 || !strings.Contains(lines[1], `"name":"new"`) || strings.Contains(lines[1], `"name":"one"`) {
		t.Fatal(out, err)
	}
}
