package topology

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	mt "github.com/wendylabsinc/wendy/go/internal/shared/meshtopology"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (n *node) WatchGraph(ctx context.Context, target meshid.Device, req *pb.CollectorRequest, send func(*pb.TopologyFrame) error) error {
	n.graphWatches.Add(1)
	return n.nodes[target].engine.WatchGraph(ctx, req, send)
}

func (n *node) WatchDirectLinks(ctx context.Context, target meshid.Device, req *pb.ReporterRequest, send func(*pb.TopologyFrame) error) error {
	nd := n.nodes[target]
	nd.reportWatches.Add(1)
	nd.active.Add(1)
	defer nd.active.Add(-1)
	if nd.unsupported {
		return status.Error(codes.Unimplemented, "legacy")
	}
	if nd.block != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-nd.block:
		}
	}
	return nd.engine.WatchDirectLinks(ctx, n.id, req, send)
}

type watcher struct {
	cancel context.CancelFunc
	frames chan *pb.TopologyFrame
	done   chan error
}

func startWatch(t *testing.T, n *node) *watcher {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	w := &watcher{cancel, make(chan *pb.TopologyFrame, 8), make(chan error, 1)}
	go func() {
		w.done <- n.engine.Watch(ctx, func(f *pb.TopologyFrame) error {
			select {
			case w.frames <- f:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	return w
}
func (w *watcher) next(t *testing.T) *pb.TopologyFrame {
	t.Helper()
	select {
	case err := <-w.done:
		t.Fatalf("watch ended early: %v", err)
	case f := <-w.frames:
		return f
	case <-time.After(2 * time.Second):
		t.Fatal("no frame")
	}
	return nil
}
func (w *watcher) stop() { w.cancel(); <-w.done; synctest.Wait() }

func TestWatchesShareDemandAndDeliverOnlyChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		a, b, c := n.nodes[n.ids[0]], n.nodes[n.ids[1]], n.nodes[n.ids[2]]
		time.Sleep(time.Minute)
		if c.active.Load() != 0 {
			t.Fatal("idle role collected reports")
		}
		one, two, three := startWatch(t, c), startWatch(t, c), startWatch(t, b)
		defer one.cancel()
		defer two.cancel()
		defer three.cancel()
		dec := mt.NewDecoder(meshid.Tenant{}, meshid.Device{}, true)
		first, ok, err := dec.Apply(one.next(t))
		if err != nil || !ok || len(first.Details) != 3 || first.Partial {
			t.Fatal(err, first)
		}
		two.next(t)
		three.next(t)
		if c.graphWatches.Load() != 1 || b.graphWatches.Load() != 1 || c.reportWatches.Load() != 1 || b.reportWatches.Load() != 1 {
			t.Fatal("collection was not shared")
		}
		f, err := a.engine.Get(t.Context())
		if err != nil || f.Directory == nil || c.reportCalls.Load() != 0 || b.reportCalls.Load() != 0 {
			t.Fatal("Get did not join live collection", err)
		}
		time.Sleep(10 * time.Second)
		if len(one.frames) != 0 {
			t.Fatal("idle frames")
		}
		// This entry can fill in a changed label independently of the collector.
		s := *c.snapshot.Load()
		s.Devices = slices.Clone(s.Devices)
		s.Devices[0].Name = "renamed"
		c.snapshot.Store(&s)
		diff := one.next(t)
		if diff.Snapshot != pb.TopologyFrame_SNAPSHOT_DELTA || len(diff.GetDirectory().GetPatches()) != 1 || len(diff.Rows) != 0 || len(diff.DropLink) != 0 {
			t.Fatal(diff)
		}
		g, _, err := dec.Apply(diff)
		if err != nil || g.Details[a.id].Name != "renamed" {
			t.Fatal(err, g)
		}
		// A link change is carried through both hops as a sparse cost update.
		second := *b.snapshot.Load()
		second.Links = slices.Clone(second.Links)
		second.Links[0].Cost = 128
		b.snapshot.Store(&second)
		diff = one.next(t)
		if len(diff.SetCost) != 1 || diff.Directory != nil || len(diff.Rows) != 0 {
			t.Fatal(diff)
		}
		g, _, err = dec.Apply(diff)
		if err != nil || g.Reports[b.id].Links[0].Cost != 128 {
			t.Fatal(err, g)
		}
		one.stop()
		three.stop()
		if c.active.Load() != 1 || b.active.Load() != 1 {
			t.Fatal("other subscribers lost reports")
		}
		two.stop()
		if c.active.Load() != 0 || b.active.Load() != 0 {
			t.Fatal("report streams leaked")
		}
	})
}

func TestWatchFollowsNewRunAndResetsBaseline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		a, b, c := n.nodes[n.ids[0]], n.nodes[n.ids[1]], n.nodes[n.ids[2]]
		w := startWatch(t, b)
		defer w.cancel()
		w.next(t)
		for i, holder := range []*node{c, b, a} {
			old := n.holder.Swap(&binding{holder.id, uint64(i + 200)})
			n.nodes[old.holder].engine.StopRun(old.run)
			f := w.next(t)
			g, err := decode(holder.id.Tenant(), meshid.Device{}, true, f)
			if err != nil || len(g.Reports) != 3 || g.Partial {
				t.Fatal(err, g)
			}
			time.Sleep(time.Second)
			if len(w.frames) != 0 {
				t.Fatal("unexpected handoff update")
			}
		}
		w.stop()
		for _, nd := range n.nodes {
			if nd.active.Load() != 0 {
				t.Fatal("stream leak")
			}
		}
	})
}

func TestWatchBoundedStartupAndCoverage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		a, b, c := n.nodes[n.ids[0]], n.nodes[n.ids[1]], n.nodes[n.ids[2]]
		b.unsupported = true
		c.block = make(chan struct{})
		w := startWatch(t, a)
		defer w.cancel()
		time.Sleep(peerTimeout + pollInterval)
		g, err := decode(a.id.Tenant(), meshid.Device{}, true, w.next(t))
		if err != nil || !g.Partial || g.Reports[b.id].Status != mt.Unsupported || g.Reports[c.id].Status != mt.Unavailable {
			t.Fatal(err, g)
		}
		close(c.block)
		next := w.next(t)
		if next.Snapshot != pb.TopologyFrame_SNAPSHOT_DELTA || len(next.SetStatus) == 0 {
			t.Fatal(next)
		}
		w.stop()
	})
}

// A hanging collector must not hold an external watch indefinitely. A failed
// viewer send, on the other hand, never means that the collector failed.
type quietPeer struct {
	*node
	suspected int
}

func (p *quietPeer) WatchGraph(ctx context.Context, _ meshid.Device, _ *pb.CollectorRequest, _ func(*pb.TopologyFrame) error) error {
	<-ctx.Done()
	return ctx.Err()
}

func (p *quietPeer) Suspect(role string, id meshid.Device, run uint64) {
	if role == Role && p.Holds(role, id, run) {
		p.suspected++
	}
}

func TestWatchRecoveryBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := newNetwork(t)
		p := &quietPeer{node: network.nodes[network.ids[1]]}
		cfg := p.engine.cfg
		cfg.Peer = p
		cfg.Roles = p
		e := New(t.Context(), cfg)
		start := time.Now()
		err := e.Watch(t.Context(), func(*pb.TopologyFrame) error { t.Fatal("unexpected send"); return nil })
		if status.Code(err) != codes.Unavailable || time.Since(start) != recoveryTimeout || p.suspected != 1 {
			t.Fatalf("expected one recheck and bounded recovery, got %v in %v after %d probes", err, time.Since(start), p.suspected)
		}
		cfg.Peer = p.node
		e = New(t.Context(), cfg)
		err = e.Watch(t.Context(), func(*pb.TopologyFrame) error { return unavailable })
		if err != unavailable || p.suspected != 1 || p.graphWatches.Load() != 1 {
			t.Fatal("viewer failure triggered collector retry", err)
		}
	})
}

func TestMembershipChangeReconcilesAffectedStreamOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		a, b, c := n.nodes[n.ids[0]], n.nodes[n.ids[1]], n.nodes[n.ids[2]]
		w := startWatch(t, a)
		defer w.cancel()
		dec := mt.NewDecoder(meshid.Tenant{}, meshid.Device{}, true)
		if _, ok, err := dec.Apply(w.next(t)); err != nil || !ok {
			t.Fatal(err)
		}
		old := a.snapshot.Load()
		s := *old
		s.ForwardingRoutes = s.Routes[:1]
		a.snapshot.Store(&s)
		delta := w.next(t)
		g, _, err := dec.Apply(delta)
		if err != nil || !g.Partial || len(g.Reports) != 2 || len(delta.DropReporter) != 1 {
			t.Fatal(delta, g, err)
		}
		synctest.Wait()
		if c.active.Load() != 0 || b.active.Load() != 1 {
			t.Fatal("unrelated watch lost")
		}
		a.snapshot.Store(old)
		for range 2 {
			delta = w.next(t)
			g, _, err = dec.Apply(delta)
			if err != nil || delta.Snapshot != pb.TopologyFrame_SNAPSHOT_DELTA {
				t.Fatal(err, delta)
			}
			if !g.Partial {
				break
			}
		}
		if g.Partial || len(g.Reports) != 3 || b.reportWatches.Load() != 1 || c.reportWatches.Load() != 2 {
			t.Fatal("wrong membership after join", g)
		}
		w.stop()
	})
}

func TestSlowViewerDoesNotBlockAnother(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		a, c := n.nodes[n.ids[0]], n.nodes[n.ids[2]]
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := make(chan struct{})
		go func() {
			_ = a.engine.Watch(ctx, func(*pb.TopologyFrame) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			})
		}()
		<-started
		fast := startWatch(t, a)
		defer fast.cancel()
		fast.next(t)
		s := *c.snapshot.Load()
		s.Links = slices.Clone(s.Links)
		s.Links[0].Cost = 1024
		c.snapshot.Store(&s)
		if delta := fast.next(t); len(delta.SetCost) != 1 || delta.Directory != nil {
			t.Fatal(delta)
		}
		fast.stop()
		if c.active.Load() != 1 || c.reportWatches.Load() != 1 {
			t.Fatal("subscriber starved")
		}
		cancel()
		synctest.Wait()
		if c.active.Load() != 0 {
			t.Fatal("slow viewer leaked collector")
		}
	})
}
