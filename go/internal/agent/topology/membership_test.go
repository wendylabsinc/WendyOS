package topology

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
)

func TestGetExcludesPeersLostDuringCollection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		a, b, c := n.nodes[n.ids[0]], n.nodes[n.ids[1]], n.nodes[n.ids[2]]
		b.block = make(chan struct{})
		go func() {
			time.Sleep(time.Second)
			s := *a.snapshot.Load()
			s.ForwardingRoutes = s.Routes[:1]
			a.snapshot.Store(&s)
			// The remaining peer no longer has a link into the other component.
			s2 := *b.snapshot.Load()
			s2.Links = s2.Links[:1]
			b.snapshot.Store(&s2)
			close(b.block)
		}()
		f, err := a.engine.Get(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		g, err := decode(a.id.Tenant(), meshid.Device{}, true, f)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := g.Reports[c.id]; ok || len(g.Reports) != 2 || len(g.Details) != 2 {
			t.Fatal("returned peers that left while collecting", g)
		}
	})
}

type stuckCollector struct{ *node }

func (p stuckCollector) GetGraph(ctx context.Context, target meshid.Device, req *pb.CollectorRequest) (*pb.TopologyFrame, error) {
	if target == p.ids[0] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return p.node.GetGraph(ctx, target, req)
}

func TestGetAbandonsFormerCollector(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		c := n.nodes[n.ids[2]]
		cfg := c.engine.cfg
		cfg.Peer = stuckCollector{c}
		e := New(t.Context(), cfg)
		go func() { time.Sleep(time.Second); n.holder.Store(&binding{n.ids[1], 102}) }()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if _, err := e.Get(ctx); err != nil {
			t.Fatal("read did not switch to the new holder", err)
		}
	})
}
