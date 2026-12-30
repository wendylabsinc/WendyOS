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

func TestUnsupportedReporterCanUpgradeWhileReachable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		a, b, c := n.nodes[n.ids[0]], n.nodes[n.ids[1]], n.nodes[n.ids[2]]
		c.unsupported = true
		w := startWatch(t, a)
		defer w.cancel()
		w.next(t)
		synctest.Wait()
		c.unsupported = false
		s := *a.snapshot.Load()
		s.Devices = slices.Clone(s.Devices)
		s.Devices[2].Revision++
		prior := s
		a.snapshot.Store(&prior)
		time.Sleep(5 * time.Second)
		if c.reportWatches.Load() != 1 {
			t.Fatal("lease renewal redialed legacy device")
		}
		s.Devices = slices.Clone(s.Devices)
		s.Devices[2].Roles = map[string]uint64{Role: 0}
		next := s
		a.snapshot.Store(&next)
		time.Sleep(time.Second)
		synctest.Wait()
		if b.reportWatches.Load() != 1 || c.reportWatches.Load() != 2 || c.active.Load() != 1 {
			t.Fatal("did not start a live report solely for the upgraded peer")
		}
		w.stop()
	})
}

type syntheticPeer struct {
	*node
	fail bool
}

func (p syntheticPeer) WatchGraph(ctx context.Context, target meshid.Device, req *pb.CollectorRequest, send func(*pb.TopologyFrame) error) error {
	p.graphWatches.Add(1)
	g := mt.Graph{Tenant: target.Tenant(), Partial: true, Reports: map[meshid.Device]mt.Report{target: {}, p.id: {Status: mt.Stale, StaleAge: 2}}}
	f, err := encode(g, meshid.Device{}, false)
	if err != nil {
		return err
	}
	if err := send(f); err != nil {
		return err
	}
	if p.fail {
		time.Sleep(25 * time.Millisecond)
		return unavailable
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestUnstableCollectorBacksOffAfterInitialFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		b := n.nodes[n.ids[1]]
		b.engine.cfg.Peer = syntheticPeer{b, true}
		w := startWatch(t, b)
		defer w.cancel()
		w.next(t)
		time.Sleep(4 * time.Second)
		synctest.Wait()
		if count := b.graphWatches.Load(); count > 5 || count < 3 {
			t.Fatalf("rapid baseline replay: %d upstream streams in 4s", count)
		}
		w.stop()
	})
}

func TestForwardedStaleAgeAdvancesLocally(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		b := n.nodes[n.ids[1]]
		b.engine.cfg.Peer = syntheticPeer{b, false}
		w := startWatch(t, b)
		defer w.cancel()
		w.next(t)
		time.Sleep(4 * time.Second)
		f, err := b.engine.Get(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		g, err := decode(b.id.Tenant(), meshid.Device{}, true, f)
		if err != nil {
			t.Fatal(err)
		}
		if g.Reports[b.id].StaleAge < 5 || len(w.frames) != 0 {
			t.Fatal("age frozen or unnecessary updates", g.Reports[b.id], len(w.frames))
		}
		w.stop()
	})
}

// During handoff the old worker may deny the private RPC as soon as the
// route disappears, before the entry's next periodic binding check.
type replacedPeer struct{ *node }

func (p replacedPeer) WatchGraph(ctx context.Context, target meshid.Device, req *pb.CollectorRequest, send func(*pb.TopologyFrame) error) error {
	if target == p.ids[0] {
		p.holder.Store(&binding{p.ids[2], 102})
		return status.Error(codes.PermissionDenied, "membership changed")
	}
	return p.node.WatchGraph(ctx, target, req, send)
}
func TestLateFailureFromDepartedCollectorCannotEndWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		b := n.nodes[n.ids[1]]
		b.engine.cfg.Peer = replacedPeer{b}
		w := startWatch(t, b)
		defer w.cancel()
		if f := w.next(t); f.Snapshot != pb.TopologyFrame_SNAPSHOT_COMPLETE || b.graphWatches.Load() != 1 {
			t.Fatal("replacement collector was not used")
		}
		w.stop()
	})
}

func TestSnapshotReplayCannotRenewRecoveryForever(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		b := n.nodes[n.ids[1]]
		b.engine.cfg.Peer = syntheticPeer{b, true}
		ctx, cancel := context.WithTimeout(t.Context(), recoveryTimeout+3*time.Second)
		defer cancel()
		start := time.Now()
		err := b.engine.Watch(ctx, func(*pb.TopologyFrame) error { return nil })
		if status.Code(err) != codes.Unavailable || ctx.Err() != nil || time.Since(start) < recoveryTimeout {
			t.Fatalf("expected bounded recovery despite repeated snapshots, got %v after %s (%d streams)", err, time.Since(start), b.graphWatches.Load())
		}
	})
}

func (p downgradedCollector) WatchGraph(ctx context.Context, target meshid.Device, req *pb.CollectorRequest, send func(*pb.TopologyFrame) error) error {
	if target != p.ids[0] {
		return p.node.WatchGraph(ctx, target, req, send)
	}
	// The established connection breaks. The restarted Agent answers on
	// the same address before the old signed run disappears at this entry.
	if p.graphWatches.Add(1) == 1 {
		f, err := p.nodes[target].engine.GetGraph(ctx, req)
		if err != nil {
			return err
		}
		if err := send(f); err != nil {
			return err
		}
		time.Sleep(8 * time.Second)
		return unavailable
	}
	return status.Error(codes.Unimplemented, "unknown collector service")
}

func TestWatchSurvivesCollectorDowngrade(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		b := n.nodes[n.ids[1]]
		b.engine.cfg.Peer = downgradedCollector{b}
		w := startWatch(t, b)
		defer w.cancel()
		w.next(t)
		time.Sleep(10 * time.Second)
		if b.graphWatches.Load() < 2 {
			t.Fatal("did not reconnect to downgraded collector")
		}
		// With several reporters reconnecting, a real election and the
		// first collection exceeded the cold-start deadline.
		n.holder.Store(&binding{})
		time.Sleep(45 * time.Second)
		n.holder.Store(&binding{n.ids[2], 102})
		if f := w.next(t); f.Snapshot != pb.TopologyFrame_SNAPSHOT_COMPLETE {
			t.Fatal("expected a fresh baseline from the replacement")
		}
		w.stop()
	})
}
