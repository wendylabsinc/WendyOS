package topology_test

import (
	"context"
	"maps"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/WendyOS/go/babel"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshroles"
	"github.com/wendylabsinc/wendy/go/internal/agent/topology"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	mt "github.com/wendylabsinc/wendy/go/internal/shared/meshtopology"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Four in-process workers, each with a separate role manager, topology engine
// and view of the installed routes. Only the ends of the line are candidates.
// The second worker models a Lite relay using the same reporter protocol.
// Transport and publication are simulated. No election result is injected.
type line struct {
	mu                             sync.Mutex
	nodes                          [4]*member
	cut                            bool
	cached                         [4]localmesh.Manifest
	bridge                         context.Context
	disconnect                     context.CancelFunc
	probes, reads, streams, active atomic.Int32
	peerBytes                      atomic.Int64
}

type member struct {
	*line
	i             int
	id            meshid.Device
	m             localmesh.Manifest
	cost          uint16
	roles         *meshroles.Manager
	engine        *topology.Engine
	starts, stops atomic.Int32
}

func newLine(t *testing.T, ctx context.Context) *line {
	t.Helper()
	l := new(line)
	l.bridge, l.disconnect = context.WithCancel(ctx)
	tenant, err := meshid.ParseTenant(uuid.UUID{15: 42}.String())
	if err != nil {
		t.Fatal(err)
	}
	for i := range l.nodes {
		// The first candidate loses a static tie to the last one.
		d := meshid.NewDevice(tenant, uuid.UUID{15: byte(4 - i)})
		origin := localmesh.RouteOrigin{Prefix: netip.PrefixFrom(d.MeshAddress(), 128), RouterID: babel.RouterID(i + 1), Seqno: 1}
		p := localmesh.PlatformWendyOS
		if i == 1 {
			p = localmesh.PlatformLite
		}
		n := &member{line: l, id: d, i: i, cost: 128, m: localmesh.Manifest{
			Device: d.UUID(), Route: &origin, AdmittedUntil: time.Now().Add(10 * time.Minute),
			Revision: 1, Platform: p, Name: []string{"west", "relay", "entry", "east"}[i],
		}}
		n.roles = meshroles.New(meshroles.Config{Self: d, Snapshot: n.snapshot, Publish: n.publish, Probe: n.probe})
		n.engine = topology.New(ctx, topology.Config{Self: d, Snapshot: n.snapshot, Roles: n.roles, Peer: n})
		l.nodes[i] = n
	}
	for _, n := range l.nodes {
		go n.roles.Run(ctx)
	}
	return l
}

func (n *member) offer(t *testing.T) {
	t.Helper()
	_, err := n.roles.Register(topology.Role, meshroles.Handler{
		Accept: func(m localmesh.Manifest) bool { return m.Platform == localmesh.PlatformWendyOS },
		Start:  func(context.Context, uint64) error { n.starts.Add(1); return nil },
		Stop:   func(run uint64) { n.stops.Add(1); n.engine.StopRun(run) },
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (n *member) snapshot() localmesh.NodeSnapshot {
	n.mu.Lock()
	defer n.mu.Unlock()
	s := localmesh.NodeSnapshot{
		Self: n.id, CapturedAt: time.Now(),
		RouteProofs:         map[localmesh.RouteOrigin]localmesh.RouteProof{},
		RouteAuthorizations: map[localmesh.RouteOrigin]bool{},
	}
	for _, p := range n.nodes {
		// Even during a cut the directory retains live manifest leases.
		m := p.m
		separated := n.cut && n.i/2 != p.i/2
		if separated {
			m = n.cached[p.i]
		}
		s.Devices = append(s.Devices, m)
		s.RouteProofs[*m.Route] = localmesh.RouteProof{Principal: p.id.Principal(), Deadline: m.AdmittedUntil}
		s.RouteAuthorizations[*m.Route] = true
		if p == n || separated {
			continue
		}
		step := 1
		if p.i < n.i {
			step = -1
		}
		next := n.nodes[n.i+step]
		link := babel.LinkID(next.i + 1)
		if p == next {
			s.Links = append(s.Links, localmesh.PeerLink{
				ID: link, Device: p.id, Transport: localmesh.CarrierInfrastructureWiFi,
				Cost: n.cost, ForwardingReady: true,
			})
		}
		s.Routes = append(s.Routes, babel.Route{
			Prefix: m.Route.Prefix, RouterID: m.Route.RouterID, Seqno: m.Route.Seqno,
			Metric: uint16((p.i-n.i)*step) * 128, Link: link, NextHop: next.id.MeshAddress(),
		})
	}
	s.ForwardingRoutes = s.Routes
	return s
}

func (n *member) publish(_ context.Context, roles localmesh.RoleSet) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.m.Roles = maps.Clone(roles)
	n.m.Revision++
	for _, peer := range n.nodes {
		peer.roles.Notify()
	}
	return nil
}

func (l *line) partition(ctx context.Context, cut bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cut = cut
	if cut {
		for i, n := range l.nodes {
			l.cached[i] = n.m
		}
		l.disconnect()
	} else {
		l.bridge, l.disconnect = context.WithCancel(ctx)
	}
	for _, n := range l.nodes {
		n.roles.Notify()
	}
}

func (n *member) target(id meshid.Device) (*member, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, p := range n.nodes {
		if p.id == id && p != n && (!n.cut || n.i/2 == p.i/2) {
			return p, nil
		}
	}
	return nil, status.Error(codes.Unavailable, "no route")
}

func (n *member) probe(_ context.Context, d meshid.Device, role string, run uint64) (bool, bool, error) {
	n.probes.Add(1)
	p, err := n.target(d)
	if err != nil {
		return false, false, err
	}
	ready, established := p.roles.Confirm(role, run)
	return ready, established, nil
}

func (n *member) GetGraph(ctx context.Context, d meshid.Device, req *pb.CollectorRequest) (*pb.TopologyFrame, error) {
	n.reads.Add(1)
	p, err := n.target(d)
	if err != nil {
		return nil, err
	}
	return p.engine.GetGraph(ctx, req)
}

func (n *member) GetDirectLinks(ctx context.Context, d meshid.Device, req *pb.ReporterRequest) (*pb.TopologyFrame, error) {
	n.reads.Add(1)
	p, err := n.target(d)
	if err != nil {
		return nil, err
	}
	return p.engine.GetDirectLinks(ctx, n.id, req)
}

func advance(d time.Duration) {
	synctest.Wait()
	time.Sleep(d)
	synctest.Wait()
}

func (l *line) elect(t *testing.T) uint64 {
	t.Helper()
	l.nodes[0].offer(t)
	advance(70 * time.Second)
	l.nodes[3].offer(t)
	advance(10 * time.Second)
	v := l.nodes[0].roles.Lookup(topology.Role)
	for _, n := range l.nodes {
		if got := n.roles.Lookup(topology.Role); got != v || !got.Reachable || got.Holder != l.nodes[0].id || got.Run == 0 || got.Contested {
			t.Fatalf("node %d: no consensus on first holder: %+v", n.i, got)
		}
	}
	return v.Run
}

func TestTopologyElectionWithoutDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		l := newLine(t, ctx)
		run := l.elect(t)
		l.partition(ctx, true)
		advance(2 * time.Second)
		l.partition(ctx, false)
		advance(20 * time.Second)
		if l.nodes[3].starts.Load() != 0 || l.nodes[3].roles.Lookup(topology.Role).Run != run || l.nodes[0].stops.Load() != 0 {
			t.Fatal("brief loss displaced the established worker")
		}
		if l.probes.Load() != 0 || l.reads.Load() != 0 || l.streams.Load() != 0 {
			t.Fatal("idle topology opened peer calls")
		}
	})
}

func (l *line) read(t *testing.T, ctx context.Context, entry, from, to int) {
	t.Helper()
	f, err := l.nodes[entry].engine.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := proto.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	var received pb.TopologyFrame
	if err := proto.Unmarshal(wire, &received); err != nil {
		t.Fatal(err)
	}
	// External clients start with no tenant context or manifest cache.
	g, complete, err := mt.NewDecoder(meshid.Tenant{}, meshid.Device{}, true).Apply(&received)
	if err != nil || !complete {
		t.Fatalf("cold decode incomplete: %v", err)
	}
	l.check(t, g, from, to)
}

func (l *line) check(t *testing.T, g mt.Graph, from, to int) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if g.Partial || len(g.Reports) != to-from || len(g.Details) != to-from {
		t.Fatalf("unexpected coverage for [%d,%d): %+v", from, to, g)
	}
	for _, n := range l.nodes[from:to] {
		d := g.Details[n.id]
		if d.Name != n.m.Name || d.Platform != n.m.Platform || d.Unavailable {
			t.Fatalf("endpoint %d: %+v", n.i, d)
		}
		r := g.Reports[n.id]
		want := make(map[meshid.Device]bool)
		if n.i > from {
			want[l.nodes[n.i-1].id] = true
		}
		if n.i+1 < to {
			want[l.nodes[n.i+1].id] = true
		}
		for _, link := range r.Links {
			if !want[link.Peer] || link.Cost != n.cost {
				t.Fatalf("endpoint %d: unexpected link %+v", n.i, link)
			}
			delete(want, link.Peer)
		}
		if len(want) > 0 || r.Status != mt.Current {
			t.Fatalf("endpoint %d incomplete: %+v", n.i, r)
		}
	}
}

func TestTopologyThroughRelayAcrossMerge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		l := newLine(t, ctx)
		run := l.elect(t)
		l.read(t, ctx, 1, 0, 4)
		if l.reads.Load() != 4 {
			t.Fatalf("expected 1 forwarded read and 3 reports, got %d calls", l.reads.Load())
		}
		l.partition(ctx, true)
		advance(14 * time.Second)
		east := l.nodes[3]
		v := east.roles.Lookup(topology.Role)
		if !v.Reachable || v.Holder != east.id || v.Run == 0 {
			t.Fatalf("east failed to take over: %+v", v)
		}
		l.read(t, ctx, 1, 0, 2)
		l.read(t, ctx, 2, 2, 4)
		l.partition(ctx, false)
		advance(8 * time.Second)
		for _, n := range l.nodes {
			if got := n.roles.Lookup(topology.Role); !got.Reachable || got.Run != run || got.Holder != l.nodes[0].id || got.Contested {
				t.Fatalf("node %d: merge failed: %+v", n.i, got)
			}
		}
		if east.starts.Load() != 1 || east.stops.Load() != 1 || l.probes.Load() == 0 {
			t.Fatal("stand-in did not yield after a live confirmation")
		}
		l.read(t, ctx, 2, 0, 4)
	})
}

func (n *member) stream(ctx context.Context, d meshid.Device, fn func(context.Context, *topology.Engine) error) error {
	n.streams.Add(1)
	p, err := n.target(d)
	if err != nil {
		return err
	}
	if n.i/2 != p.i/2 {
		n.mu.Lock()
		bridge := n.bridge
		n.mu.Unlock()
		sub, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(bridge, cancel)()
		ctx = sub
	}
	n.active.Add(1)
	defer n.active.Add(-1)
	return fn(ctx, p.engine)
}

func (l *line) countBytes(send func(*pb.TopologyFrame) error) func(*pb.TopologyFrame) error {
	return func(f *pb.TopologyFrame) error {
		l.peerBytes.Add(int64(proto.Size(f)))
		return send(f)
	}
}

func (n *member) WatchGraph(ctx context.Context, d meshid.Device, req *pb.CollectorRequest, send func(*pb.TopologyFrame) error) error {
	return n.stream(ctx, d, func(ctx context.Context, e *topology.Engine) error { return e.WatchGraph(ctx, req, n.countBytes(send)) })
}

func (n *member) WatchDirectLinks(ctx context.Context, d meshid.Device, req *pb.ReporterRequest, send func(*pb.TopologyFrame) error) error {
	return n.stream(ctx, d, func(ctx context.Context, e *topology.Engine) error {
		return e.WatchDirectLinks(ctx, n.id, req, n.countBytes(send))
	})
}

// The viewer starts without identity or manifest hints. Keep one decoder
// across handoffs so a new baseline must replace all obsolete slots.
type viewer struct {
	stop      context.CancelFunc
	frames    chan []byte
	done      chan error
	decoder   *mt.Decoder
	graph     mt.Graph
	snapshots int
}

func (n *member) watch(parent context.Context) *viewer {
	ctx, cancel := context.WithCancel(parent)
	v := &viewer{stop: cancel, frames: make(chan []byte, 64), done: make(chan error, 1), decoder: mt.NewDecoder(meshid.Tenant{}, meshid.Device{}, true)}
	go func() {
		v.done <- n.engine.Watch(ctx, func(f *pb.TopologyFrame) error {
			b, err := proto.Marshal(f)
			if err != nil {
				return err
			}
			select {
			case v.frames <- b:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	return v
}

// Called after advance has quiesced the bubble. Return bytes sent since the
// last check, excluding transport overhead.
func (v *viewer) drain(t *testing.T) int {
	t.Helper()
	total := 0
	for {
		select {
		case err := <-v.done:
			t.Fatalf("viewer disconnected: %v", err)
		case payload := <-v.frames:
			total += len(payload)
			f := new(pb.TopologyFrame)
			if err := proto.Unmarshal(payload, f); err != nil {
				t.Fatal(err)
			}
			g, ready, err := v.decoder.Apply(f)
			if err != nil {
				t.Fatalf("invalid frame: %v, %+v", err, f)
			}
			if ready {
				if f.Snapshot != pb.TopologyFrame_SNAPSHOT_DELTA {
					v.snapshots++
				}
				v.graph = g
			}
		default:
			return total
		}
	}
}

func TestTopologyWatchDemandAndDeltas(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		l := newLine(t, ctx)
		l.elect(t)
		first, second := l.nodes[1].watch(ctx), l.nodes[2].watch(ctx)
		advance(4 * time.Second)
		for _, v := range []*viewer{first, second} {
			v.drain(t)
			l.check(t, v.graph, 0, 4)
		}
		if l.streams.Load() != 5 || l.active.Load() != 5 {
			t.Fatalf("want 2 entry and 3 reporter streams, opened %d active %d", l.streams.Load(), l.active.Load())
		}
		l.peerBytes.Store(0)
		first.stop()
		advance(4 * time.Second)
		if l.active.Load() != 4 || second.drain(t) != 0 || l.peerBytes.Load() != 0 {
			t.Fatal("cancelling a viewer disturbed shared collection")
		}
		l.mu.Lock()
		l.nodes[3].cost = 64
		l.mu.Unlock()
		advance(2 * time.Second)
		if got := second.drain(t); got != 2 {
			t.Fatalf("one cost edit required %d payload bytes, want 2", got)
		}
		// One delta from reporter to collector and one from collector to entry.
		if got := l.peerBytes.Swap(0); got != 4 {
			t.Fatalf("one cost edit required %d internal payload bytes, want 2 per RPC", got)
		}
		l.check(t, second.graph, 0, 4)
		l.mu.Lock()
		l.nodes[1].m.Name = "relay2"
		l.nodes[1].m.Revision++
		l.mu.Unlock()
		advance(2 * time.Second)
		if got := second.drain(t); got == 0 || got > 20 || second.snapshots != 1 {
			t.Fatalf("rename required %d bytes, %d total baselines", got, second.snapshots)
		}
		l.check(t, second.graph, 0, 4)
		if got := l.peerBytes.Load(); got != 0 {
			t.Fatalf("manifest-only rename caused %d bytes of peer traffic", got)
		}
		second.stop()
		advance(6 * time.Second)
		if l.active.Load() != 0 || l.streams.Load() != 5 {
			t.Fatalf("remaining %d streams, opened %d", l.active.Load(), l.streams.Load())
		}
	})
}

func TestTopologyWatchFollowsElectedWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		l := newLine(t, ctx)
		l.elect(t)
		v := l.nodes[2].watch(ctx)
		advance(4 * time.Second)
		v.drain(t)
		l.check(t, v.graph, 0, 4)
		l.partition(ctx, true)
		advance(17 * time.Second)
		v.drain(t)
		l.check(t, v.graph, 2, 4)
		if v.snapshots != 2 {
			t.Fatalf("expected one replacement baseline on split, got %d total", v.snapshots)
		}
		l.partition(ctx, false)
		advance(14 * time.Second)
		v.drain(t)
		l.check(t, v.graph, 0, 4)
		if v.snapshots != 3 {
			t.Fatalf("expected one replacement baseline on merge, got %d total", v.snapshots)
		}
		v.stop()
		advance(6 * time.Second)
		if l.active.Load() != 0 {
			t.Fatalf("leaked %d streams", l.active.Load())
		}
	})
}
