package topology

import (
	"context"
	"net/netip"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/WendyOS/go/babel"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshroles"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	mt "github.com/wendylabsinc/wendy/go/internal/shared/meshtopology"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A -- B -- C, with B also serving as a non-leader entry. Only authenticated
// installed origins should be read. Each node knows only its own adjacency.
type network struct {
	ids    []meshid.Device
	nodes  map[meshid.Device]*node
	holder atomic.Pointer[binding]
}
type node struct {
	*network
	id                                  meshid.Device
	snapshot                            atomic.Pointer[localmesh.NodeSnapshot]
	engine                              *Engine
	graphCalls, reportCalls             atomic.Int32
	graphWatches, reportWatches, active atomic.Int32
	block                               chan struct{}
	unsupported                         bool
}

func newNetwork(t *testing.T) *network {
	t.Helper()
	tenant, _ := meshid.ParseTenant(uuid.Nil.String())
	n := &network{nodes: map[meshid.Device]*node{}}
	for i := 1; i <= 3; i++ {
		id := meshid.NewDevice(tenant, uuid.UUID{15: byte(i)})
		n.ids = append(n.ids, id)
		n.nodes[id] = &node{network: n, id: id}
	}
	n.holder.Store(&binding{n.ids[0], 101})
	for i, id := range n.ids {
		s := localmesh.NodeSnapshot{Self: id, RouteProofs: map[localmesh.RouteOrigin]localmesh.RouteProof{}, RouteAuthorizations: map[localmesh.RouteOrigin]bool{}}
		until := time.Now().Add(time.Hour)
		for j, peer := range n.ids {
			origin := localmesh.RouteOrigin{Prefix: netip.PrefixFrom(peer.MeshAddress(), 128), RouterID: babel.RouterID(j + 1), Seqno: 1}
			s.Devices = append(s.Devices, localmesh.Manifest{
				Device: peer.UUID(), Route: &origin, AdmittedUntil: until, Platform: localmesh.PlatformWendyOS, Name: []string{"north", "central", "south"}[j],
			})
			s.RouteAuthorizations[origin] = true
			s.RouteProofs[origin] = localmesh.RouteProof{Principal: peer.Principal(), Deadline: until}
			if id == peer {
				continue
			}
			s.Routes = append(s.Routes, babel.Route{Prefix: origin.Prefix, RouterID: origin.RouterID, Seqno: 1, Metric: 100})
			if i == 1 || j == 1 {
				s.Links = append(s.Links, localmesh.PeerLink{Device: peer, ID: babel.LinkID(j + 1), Transport: localmesh.CarrierEthernet, Cost: 64})
			}
		}
		s.ForwardingRoutes = s.Routes
		nd := n.nodes[id]
		nd.snapshot.Store(&s)
		nd.engine = New(t.Context(), Config{Self: id, Snapshot: func() localmesh.NodeSnapshot { return *nd.snapshot.Load() }, Roles: nd, Peer: nd})
	}
	return n
}

func (n *node) Lookup(string) meshroles.View {
	h := n.holder.Load()
	return meshroles.View{Holder: h.holder, Run: h.run, Reachable: h.run != 0}
}
func (n *node) Confirm(_ string, run uint64) (bool, bool) {
	return n.Holds(Role, n.id, run), true
}
func (n *node) Holds(_ string, peer meshid.Device, run uint64) bool {
	return *n.holder.Load() == (binding{peer, run})
}
func (n *node) GetGraph(ctx context.Context, target meshid.Device, req *pb.CollectorRequest) (*pb.TopologyFrame, error) {
	n.graphCalls.Add(1)
	return n.nodes[target].engine.GetGraph(ctx, req)
}
func (n *node) GetDirectLinks(ctx context.Context, target meshid.Device, req *pb.ReporterRequest) (*pb.TopologyFrame, error) {
	nd := n.nodes[target]
	nd.reportCalls.Add(1)
	if nd.unsupported {
		return nil, status.Error(codes.Unimplemented, "legacy")
	}
	if nd.block != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-nd.block:
		}
	}
	return nd.engine.GetDirectLinks(ctx, n.id, req)
}

func TestFullSnapshotThroughNonLeader(t *testing.T) {
	n := newNetwork(t)
	a, c := n.nodes[n.ids[0]], n.nodes[n.ids[2]]
	f, err := c.engine.Get(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	g, err := decode(c.id.Tenant(), meshid.Device{}, true, f)
	if err != nil {
		t.Fatal(err)
	}
	if g.Partial || len(g.Reports) != 3 || len(g.Details) != 3 || len(g.Reports[n.ids[1]].Links) != 2 || g.Details[a.id].Name != "north" {
		t.Fatalf("%+v", g)
	}
	if c.graphCalls.Load() != 1 || a.graphCalls.Load() != 0 || a.reportCalls.Load() != 0 || c.reportCalls.Load() != 1 {
		t.Fatal("recursive or unnecessary request")
	}
}

func TestTerminalGuardsAndPartialRead(t *testing.T) {
	n := newNetwork(t)
	a, b, c := n.nodes[n.ids[0]], n.nodes[n.ids[1]], n.nodes[n.ids[2]]
	ctx := t.Context()
	for _, nd := range []*node{a, b} {
		if _, err := nd.engine.GetGraph(ctx, &pb.CollectorRequest{ExpectedRun: 55}); status.Code(err) != codes.Unavailable {
			t.Fatal(err)
		}
	}
	if _, err := b.engine.GetGraph(ctx, &pb.CollectorRequest{ExpectedRun: 101}); status.Code(err) != codes.Unavailable {
		t.Fatal(err)
	}
	if _, err := c.engine.GetDirectLinks(ctx, b.id, &pb.ReporterRequest{CollectorRun: 101}); status.Code(err) != codes.PermissionDenied {
		t.Fatal(err)
	}
	if _, err := c.engine.GetDirectLinks(ctx, a.id, &pb.ReporterRequest{CollectorRun: 55}); status.Code(err) != codes.PermissionDenied {
		t.Fatal(err)
	}
	if b.graphCalls.Load() != 0 {
		t.Fatal("terminal method forwarded")
	}
	b.unsupported = true
	s := *a.snapshot.Load()
	s.ForwardingRoutes = s.Routes[:1]
	a.snapshot.Store(&s)
	f, err := a.engine.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	g, err := decode(a.id.Tenant(), meshid.Device{}, true, f)
	if err != nil {
		t.Fatal(err)
	}
	if !g.Partial || len(g.Reports) != 2 || g.Reports[b.id].Status != mt.Unsupported || c.reportCalls.Load() != 0 {
		t.Fatalf("bad coverage: %+v", g)
	}
}

func TestSharedReadSurvivesOneCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		a, c := n.nodes[n.ids[0]], n.nodes[n.ids[2]]
		c.block = make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		failed := make(chan error, 1)
		success := make(chan error, 1)
		go func() { _, err := a.engine.Get(ctx); failed <- err }()
		synctest.Wait()
		go func() { _, err := a.engine.Get(t.Context()); success <- err }()
		synctest.Wait()
		cancel()
		if err := <-failed; err != context.Canceled {
			t.Fatal(err)
		}
		close(c.block)
		if err := <-success; err != nil {
			t.Fatal(err)
		}
		if c.reportCalls.Load() != 1 {
			t.Fatal("duplicate report request")
		}
	})
}

func TestPartialEntryAsksLeaderForDirectory(t *testing.T) {
	n := newNetwork(t)
	c := n.nodes[n.ids[2]]
	s := *c.snapshot.Load()
	s.Devices = s.Devices[1:]
	c.snapshot.Store(&s)
	f, err := c.engine.Get(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	g, err := decode(c.id.Tenant(), meshid.Device{}, true, f)
	if err != nil || g.Details[n.ids[0]].Name != "north" || g.Partial {
		t.Fatal(err, g)
	}
}

type slowForwarder struct{ *node }

func (p slowForwarder) GetGraph(ctx context.Context, target meshid.Device, req *pb.CollectorRequest) (*pb.TopologyFrame, error) {
	f, err := p.node.GetGraph(ctx, target, req)
	// Model a response delivered just beyond the collection budget.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(collectionTimeout - peerTimeout + time.Millisecond):
		return f, err
	}
}

func TestForwardedPartialResultHasTransitBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		b, c := n.nodes[n.ids[1]], n.nodes[n.ids[2]]
		b.block = make(chan struct{})
		cfg := c.engine.cfg
		cfg.Peer = slowForwarder{c}
		f, err := New(t.Context(), cfg).Get(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		g, err := decode(c.id.Tenant(), meshid.Device{}, true, f)
		if err != nil || !g.Partial || g.Reports[b.id].Status != mt.Unavailable {
			t.Fatal(err, g)
		}
	})
}

type downgradedCollector struct{ *node }

func (p downgradedCollector) GetGraph(context.Context, meshid.Device, *pb.CollectorRequest) (*pb.TopologyFrame, error) {
	p.graphCalls.Add(1)
	return nil, status.Error(codes.Unimplemented, "unknown collector service")
}

func TestGetWithStaleCollectorAdvertisement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		b := n.nodes[n.ids[1]]
		b.engine.cfg.Peer = downgradedCollector{b}
		_, err := b.engine.Get(t.Context())
		if status.Code(err) != codes.Unavailable || b.graphCalls.Load() != 2 {
			t.Fatalf("expected a bounded retry of the stale hint, got %v after %d calls", err, b.graphCalls.Load())
		}
	})
}
