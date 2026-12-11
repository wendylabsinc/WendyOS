package services

import (
	"context"
	"errors"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"net/netip"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"go.uber.org/zap"
)

func TestAppLANDialPaths(t *testing.T) {
	peer := appTestMeshDevice(t)
	source, err := meshid.ParseDevice(peer.Tenant(), "33333333-3333-4333-8333-333333333333")
	if err != nil {
		t.Fatal(err)
	}
	ca, issue := newRPCPolicyIssuer(t)
	cert, key := issue(3, "", source.Principal())
	app := NewMeshAppDialer(NewMeshDialer(zap.NewNop(), cert, key, ca, nil))
	lan := &appLANRuntime{client: new(meshsession.Client)}
	app.lan.Store(lan)
	lan.discovery.refreshed = time.Now()
	lan.discovery.rows = map[string]models.LANDevice{
		"other":  {IsMTLS: true, PrincipalURI: source.Principal(), IPAddress: "192.0.2.1", Port: 50052},
		"target": {IsMTLS: true, PrincipalURI: peer.Principal(), IPAddress: "192.0.2.5", Addresses: []string{"192.0.2.5", "192.0.2.6"}, Port: 50052},
	}
	for _, udp := range []bool{false, true} {
		var attempts []netip.AddrPort
		wantPort := uint16(meshsession.TLSPort)
		if udp {
			wantPort = meshsession.Port
		}
		open := func(_ context.Context, _ *meshsession.Client, addr netip.AddrPort) (bool, error) {
			attempts = append(attempts, addr)
			if len(attempts) == 1 {
				return false, meshsession.ErrNoRoute
			}
			return true, nil
		}
		ok, err := dialLANApplication(context.Background(), app, peer, 9000, udp, open)
		if err != nil || !ok || len(attempts) != 2 || attempts[0] != netip.AddrPortFrom(netip.MustParseAddr("192.0.2.5"), wantPort) || attempts[1] != netip.AddrPortFrom(netip.MustParseAddr("192.0.2.6"), wantPort) {
			t.Fatalf("udp=%v attempts=%v result=%v %v", udp, attempts, ok, err)
		}
		attempts = nil
		_, err = dialLANApplication(context.Background(), app, peer, 9001, udp, func(_ context.Context, _ *meshsession.Client, addr netip.AddrPort) (bool, error) {
			attempts = append(attempts, addr)
			return false, meshsession.ErrDenied
		})
		if !errors.Is(err, meshsession.ErrDenied) || len(attempts) != 1 {
			t.Fatalf("udp=%v retried a port denial: %v %v", udp, attempts, err)
		}
	}
	_, err = dialLANApplication(context.Background(), app, peer, 50052, false, func(context.Context, *meshsession.Client, netip.AddrPort) (bool, error) {
		t.Fatal("agent management port sent through LAN app session")
		return false, nil
	})
	if !errors.Is(err, meshsession.ErrNoRoute) {
		t.Fatal(err)
	}
}

func TestAppLANDiscoveryPublishesEarlyAndReplacesStaleHints(t *testing.T) {
	peer := appTestMeshDevice(t)
	d := appLANDiscovery{rows: make(map[string]models.LANDevice), changed: make(chan struct{})}
	events := make(chan discovery.LANEvent)
	done := make(chan struct{})
	go func() { d.collect(events); close(done) }()
	answered := make(chan []netip.AddrPort, 1)
	go func() { answered <- d.addresses(context.Background(), peer) }()
	row := models.LANDevice{ID: "camera", PrincipalURI: peer.Principal(), IsMTLS: true, Port: 50052, IPAddress: "192.0.2.9"}
	// The initial discovery has no earlier snapshot to answer from.
	select {
	case <-answered:
		t.Fatal("initial lookup returned before the first browse found the peer")
	case <-time.After(500 * time.Millisecond):
	}
	events <- discovery.LANEvent{Kind: discovery.LANFound, Device: row}
	select {
	case got := <-answered:
		if len(got) != 1 || got[0].Addr().String() != row.IPAddress {
			t.Fatalf("early hints %v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("lookup waited for browse completion")
	}
	close(events)
	<-done
	// A refresh preserves the previous visible snapshot while it is collecting.
	empty := make(chan discovery.LANEvent)
	go func() {
		if len(d.addresses(context.Background(), peer)) != 1 {
			t.Error("lost cached hint before refresh finished")
		}
		close(empty)
	}()
	d.collect(empty)
	if got := d.addresses(context.Background(), peer); len(got) != 0 {
		t.Fatalf("stale hints %v", got)
	}
}

func TestAppLANColdMissCoalescesAndDoesNotBlockFallback(t *testing.T) {
	peer := appTestMeshDevice(t)
	row := models.LANDevice{ID: "camera", PrincipalURI: peer.Principal(), IsMTLS: true, Port: 50052, IPAddress: "192.0.2.9"}
	d := appLANDiscovery{rows: map[string]models.LANDevice{"camera": row}, request: make(chan struct{}, 1), refreshed: time.Now().Add(-24 * time.Hour)}
	for range 2 {
		if hints := d.addresses(t.Context(), peer); len(hints) != 1 {
			t.Fatal("last known hint unavailable on the first dial after idle")
		}
	}
	if len(d.request) != 1 {
		t.Fatal("concurrent refresh requests were not coalesced")
	}
	<-d.request
	empty := make(chan discovery.LANEvent)
	close(empty)
	d.collect(empty)
	// A peer missing from the last completed snapshot must not delay fallback for a full browse.
	d.refreshed = time.Now().Add(-2 * lanHintFresh)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if hints := d.addresses(ctx, peer); len(hints) != 0 || ctx.Err() != nil {
		t.Fatalf("cold miss: %v, %v", hints, ctx.Err())
	}
	if len(d.request) != 1 {
		t.Fatal("missing asynchronous refresh")
	}
}

func TestAppLANRemembersPeerWithoutListener(t *testing.T) {
	peer := appTestMeshDevice(t)
	source, err := meshid.ParseDevice(peer.Tenant(), "33333333-3333-4333-8333-333333333333")
	if err != nil {
		t.Fatal(err)
	}
	ca, issue := newRPCPolicyIssuer(t)
	cert, key := issue(3, "", source.Principal())
	app := NewMeshAppDialer(NewMeshDialer(zap.NewNop(), cert, key, ca, nil))
	now := time.Now()
	app.mesh.now = func() time.Time { return now }
	lan := &appLANRuntime{client: new(meshsession.Client)}
	app.lan.Store(lan)
	lan.discovery.refreshed = time.Now()
	lan.discovery.rows = map[string]models.LANDevice{
		"target": {IsMTLS: true, PrincipalURI: peer.Principal(), IPAddress: "192.0.2.5", Addresses: []string{"192.0.2.6"}, Port: 50052},
	}
	attempts, fail := 0, error(context.DeadlineExceeded)
	open := func(context.Context, *meshsession.Client, netip.AddrPort) (bool, error) {
		attempts++
		return fail == nil, fail
	}
	dial := func(udp bool) error {
		_, err := dialLANApplication(context.Background(), app, peer, 9000, udp, open)
		return err
	}
	// An older or mesh-disabled peer is visible on the LAN but never answers.
	if err := dial(true); !errors.Is(err, meshsession.ErrNoRoute) || attempts != 2 {
		t.Fatalf("first dial: attempts=%d err=%v", attempts, err)
	}
	if err := dial(true); !errors.Is(err, meshsession.ErrNoRoute) || attempts != 2 {
		t.Fatalf("repeat dial tried the silent peer again: attempts=%d err=%v", attempts, err)
	}
	// TCP and UDP use different listeners and are remembered separately.
	if err := dial(false); !errors.Is(err, meshsession.ErrNoRoute) || attempts != 4 {
		t.Fatalf("TCP dial: attempts=%d err=%v", attempts, err)
	}
	now = now.Add(lanMissTTL + time.Second)
	fail = nil
	if err := dial(true); err != nil || attempts != 5 {
		t.Fatalf("dial after the miss expired: attempts=%d err=%v", attempts, err)
	}
	// A caller that gives up proves nothing about the peer.
	fail = context.Canceled
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := dialLANApplication(ctx, app, peer, 9000, false, open); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	now = now.Add(lanMissTTL + time.Second)
	fail = nil
	before := attempts
	if err := dial(false); err != nil || attempts != before+1 {
		t.Fatalf("cancelled dial was remembered as a miss: attempts=%d err=%v", attempts-before, err)
	}
}

func TestAppLANPeerAbsentFromSnapshotDoesNotWait(t *testing.T) {
	peer := appTestMeshDevice(t)
	d := appLANDiscovery{rows: map[string]models.LANDevice{}, request: make(chan struct{}, 1), refreshed: time.Now().Add(-time.Minute)}
	for range 2 { // the second dial finds the refresh already pending
		started := time.Now()
		if hints := d.addresses(t.Context(), peer); len(hints) != 0 {
			t.Fatalf("hints %v", hints)
		}
		if waited := time.Since(started); waited > 50*time.Millisecond {
			t.Fatalf("dial to a peer outside the LAN waited %s for discovery", waited)
		}
	}
	if len(d.request) != 1 {
		t.Fatal("missing asynchronous refresh")
	}
}
