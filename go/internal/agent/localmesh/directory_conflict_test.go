package localmesh

import (
	"errors"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/netgossip"
	"github.com/wendylabsinc/wendy/go/internal/agent/netwire"
)

// One origin can sign two different bodies at a single revision. The first
// admitted body stays and the second is dropped like a stale one, so the
// neighbour that merely relayed it keeps its carrier.
func TestConflictingManifestRevisionKeepsFirstBodyAndRelayingCarrier(t *testing.T) {
	f := newHandoffActorFixture(t)
	n, now := f.nodes[0], f.now()
	origin := testCredentialsFor(t, testPrincipal(testTenantUUID, testDeviceCID))
	if _, err := n.cache.Put(origin.Certificate.Certificate, now); err != nil {
		t.Fatal(err)
	}
	m := routeManifest(origin.Device, now)
	first := signRenewedRoute(t, m, origin, now)
	m.Name = "other body"
	second := signRenewedRoute(t, m, origin, now)
	if changed, err := n.directory.Accept(first, now); err != nil || !changed {
		t.Fatal("first body not admitted", changed, err)
	}
	if _, err := n.directory.Accept(second, now); !errors.Is(err, ErrConflictingManifest) {
		t.Fatal("same revision with another body was not a conflict", err)
	}
	// The neighbour on link 1 relays the other body; it is not the origin.
	f.proof(0, second)
	if f.links[0].closed {
		t.Fatal("conflicting revision closed the relaying carrier")
	}
	if _, current := n.directory.RecordDeadline(first, now); !current {
		t.Fatal("conflicting revision replaced the first admitted body")
	}
}

// Router links deliver the conflicting body through HAVE/WANT. It resolves
// like a stale one: the finished download releases its claim and leaves a
// short receipt, so another neighbour's copy is not fetched again.
func TestConflictingManifestRevisionResolvesGossipClaimLikeStale(t *testing.T) {
	d, chain, key, device, now := directoryFixture(t)
	m := routeManifest(device, now)
	first := signRouteTestManifest(t, m, chain, key, now)
	m.Name = "other body"
	second := signRouteTestManifest(t, m, chain, key, now)
	if _, err := d.Accept(first, now); err != nil {
		t.Fatal(err)
	}
	pool := netgossip.NewPool()
	receiver := NewSynchronizer(d, d.cache, pool)
	defer receiver.Close()
	source := netgossip.NewPool().NewSession(netgossip.Manifest)
	defer source.Close()
	payload, err := netwire.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	have := source.Offer(payload, now.Add(time.Minute), now)
	wants, _, err := receiver.Receive(ControlMessage{Kind: "gossip", Gossip: have}, now)
	if err != nil || len(wants) != 1 {
		t.Fatal(wants, err)
	}
	if changed := deliverClaimTestData(t, source, receiver, wants[0].Gossip, now); len(changed) != 0 {
		t.Fatal("conflicting revision changed the directory")
	}
	if _, current := d.RecordDeadline(first, now); !current {
		t.Fatal("conflicting revision replaced the first admitted body")
	}
	alternate := pool.NewSession(netgossip.Manifest)
	defer alternate.Close()
	if next, _, err := alternate.Receive(*have, now); err != nil || next != nil || pool.PayloadStats().Downloads != 0 {
		t.Fatal("conflicting revision kept its claim or was fetched again", next, err)
	}
}
