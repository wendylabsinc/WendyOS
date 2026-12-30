package localmesh_test

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshroles"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// Both managers use production signing, coalescing, TLS carriers, gossip,
// receiver leases and Babel forwarding. Only Confirm's RPC hop is local.
func TestRoleHandoffAcrossSignedPacketRuntimes(t *testing.T) {
	if os.Getenv("WENDY_E2E_MESH_ROLES") != "1" {
		t.Skip("set WENDY_E2E_MESH_ROLES=1 for real-time TLS mesh convergence")
	}
	ca, cb := localmesh.ServiceRuntimeCredentials(t)
	a, b := startServicePacketRuntime(t, t.TempDir(), ca), startServicePacketRuntime(t, t.TempDir(), cb)
	peers := map[meshid.Device]*meshroles.Manager{}
	const role = "example.worker.v1"
	var confirms atomic.Int32
	for _, runtime := range []*clockPacketRuntime{a, b} {
		node := runtime.node
		m := meshroles.New(meshroles.Config{Self: node.Credentials.Device, Snapshot: node.Snapshot, Publish: node.ReplaceRoles,
			Probe: func(ctx context.Context, d meshid.Device, name string, run uint64) (bool, bool, error) {
				confirms.Add(1)
				ready, old := peers[d].Confirm(name, run)
				return ready, old, nil
			}})
		if _, err := m.Register(role, meshroles.Handler{}); err != nil {
			t.Fatal(err)
		}
		peers[node.Credentials.Device] = m
	}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); wg.Wait() })
	left, right := peers[ca.Device], peers[cb.Device]
	const restricted = "example.other.v1"
	if _, err := left.Register(restricted, meshroles.Handler{}); err != nil {
		t.Fatal(err)
	}
	for _, manager := range peers {
		wg.Go(func() { manager.Run(ctx) })
	}
	clockWait(t, func() bool {
		return left.Lookup(role).Reachable && right.Lookup(role).Reachable && left.Lookup(restricted).Reachable
	}, "isolated roles never active")
	before := map[meshid.Device]meshroles.View{ca.Device: left.Lookup(role), cb.Device: right.Lookup(role)}
	unique := left.Lookup(restricted)
	connectClockPacketRuntimes(t, a, b)
	clockWait(t, func() bool { return left.Lookup(role).Contested && right.Lookup(role).Contested }, "independent holders did not discover each other")
	clockWait(t, func() bool {
		v := left.Lookup(role)
		return v.Reachable && !v.Contested && v == right.Lookup(role) && v == before[v.Holder] && right.Lookup(restricted) == unique
	}, "one ready survivor and the separately eligible worker did not converge")
	if confirms.Load() == 0 {
		t.Fatal("yielded without confirmation")
	}
	first := meshroles.Reachable(b.node.Snapshot(), time.Now())[ca.Device]
	if first.Route == nil {
		t.Fatal("missing admitted origin")
	}
	localmesh.RequestServiceRuntimeRenewal(t, a.node)
	clockWait(t, func() bool {
		current := meshroles.Reachable(b.node.Snapshot(), time.Now())[ca.Device]
		return current.Route != nil && current.Route.Seqno != first.Route.Seqno && current.Revision > first.Revision && right.Holds(restricted, ca.Device, unique.Run)
	}, "renewed sequence did not preserve the held run")
}
