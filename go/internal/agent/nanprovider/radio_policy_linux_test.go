//go:build linux

package nanprovider

import (
	"fmt"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

func testTenant(t *testing.T) meshid.Tenant {
	t.Helper()
	tenant, err := meshid.ParseTenant("5b8c6c8e-2f9f-4b4a-9a4f-6e2d8c9a0b12")
	if err != nil {
		t.Fatal(err)
	}
	return tenant
}

// testDevice builds a deterministic device whose UUID sorts by n, so ordering
// assertions read like the old asset-ID tests.
func testDevice(t *testing.T, n uint16) meshid.Device {
	t.Helper()
	id, err := meshid.ParseDevice(testTenant(t), fmt.Sprintf("018b8657-2f1a-4d3e-9c1a-%012x", n))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestRadioFourNeighborBoundWithoutUUIDOrdering(t *testing.T) {
	now := time.Unix(1_000, 0)
	active := map[string]*radioLink{}
	attempts := map[string]time.Time{}
	self := testDevice(t, 460)
	for i := 0; i < 4; i++ {
		nmi := "02:00:00:00:00:0" + string(rune('1'+i))
		peer := testDevice(t, 461+uint16(i))
		if !shouldInitiate(self, peer, nmi, active, attempts, now, localmesh.NANMaxConnections) {
			t.Fatalf("eligible outgoing neighbor %d rejected", i)
		}
		active[nmi] = &radioLink{peer: radioPeer{Device: peer, NMI: nmi}}
	}
	if shouldInitiate(self, testDevice(t, 465), "02:00:00:00:00:05", active, attempts, now, localmesh.NANMaxConnections) ||
		shouldAccept(self, testDevice(t, 459), "02:00:00:00:00:05", active, localmesh.NANMaxConnections) ||
		shouldConnect("02:00:00:00:00:04", testDevice(t, 459), active, localmesh.NANMaxConnections) {
		t.Fatal("fifth neighbor admitted")
	}
	if !shouldInitiate(self, testDevice(t, 459), "02:00:00:00:00:04", nil, attempts, now, localmesh.NANMaxConnections) ||
		!shouldAccept(self, testDevice(t, 461), "02:00:00:00:00:04", nil, localmesh.NANMaxConnections) {
		t.Fatal("UUID order incorrectly gates admission")
	}
	if !shouldConnect("02:00:00:00:00:01", testDevice(t, 461), active, localmesh.NANMaxConnections) ||
		shouldConnect("02:00:00:00:00:01", testDevice(t, 462), active, localmesh.NANMaxConnections) {
		t.Fatal("existing path device binding changed")
	}
}

func TestRadioRetryAndInputBounds(t *testing.T) {
	now := time.Unix(1_000, 0)
	const nmi = "02:00:00:00:00:02"
	retryAt := map[string]time.Time{}
	var candidate radioCandidate
	backOffRadioAttempt(retryAt, nmi, now, candidate.retryDelay("", nmi))
	deadline := retryAt[nmi]
	if deadline.Sub(now) < 10*time.Second || deadline.Sub(now) > time.Minute {
		t.Fatalf("retry delay %v is outside 10–60 seconds", deadline.Sub(now))
	}
	if shouldInitiate(testDevice(t, 1), testDevice(t, 2), nmi, nil, retryAt, deadline.Add(-time.Nanosecond), localmesh.NANMaxConnections) ||
		!shouldInitiate(testDevice(t, 1), testDevice(t, 2), nmi, nil, retryAt, deadline, localmesh.NANMaxConnections) ||
		!shouldAccept(testDevice(t, 1), testDevice(t, 2), nmi, nil, localmesh.NANMaxConnections) {
		t.Fatal("failure backoff must delay only the outgoing attempt")
	}
	for _, bad := range []string{"", "0", "256", "1 other=field", "-1"} {
		if validNDPID(bad) {
			t.Fatalf("accepted invalid NDP ID %q", bad)
		}
	}
	for _, bad := range []string{"", "0", "1 peer_nmi=spoof", "-1"} {
		if validHandle(bad) {
			t.Fatalf("accepted invalid supplicant handle %q", bad)
		}
	}
	if shouldConnect("not-a-mac", testDevice(t, 2), nil, localmesh.NANMaxConnections) {
		t.Fatal("malformed NMI admitted")
	}
}

func TestRadioFirstAttemptUsesManagementMACAndDoesNotSlide(t *testing.T) {
	const lower, higher = "02:00:00:00:00:09", "02:00:00:00:00:0a"
	now := time.Unix(1_000, 0)
	var preferred, delayed, unknown radioCandidate
	preferred.observe(testDevice(t, 2), "1", lower, "02:00:00:00:00:0A", now)
	delayed.observe(testDevice(t, 1), "1", higher, lower, now)
	if preferred.firstAttempt != now {
		t.Fatal("lower NAN MAC should be eligible immediately")
	}
	deadline := delayed.firstAttempt
	if deadline.Sub(now) < 5*time.Second || deadline.Sub(now) > 10*time.Second {
		t.Fatalf("initial delay %v is outside 5–10 seconds", deadline.Sub(now))
	}
	unknown.observe(testDevice(t, 1), "1", "", lower, now)
	if delay := unknown.firstAttempt.Sub(now); delay < 5*time.Second || delay > 10*time.Second {
		t.Fatalf("missing management MAC delay = %v, want 5–10 seconds", delay)
	}
	refreshed := now.Add(time.Second)
	delayed.observe(testDevice(t, 1), "2", higher, lower, refreshed)
	if delayed.firstAttempt != deadline || delayed.handle != "2" || delayed.seen != refreshed {
		t.Fatal("rediscovery must refresh the target without pushing back the attempt")
	}
}

func TestRadioDoesNotDialDuringAcceptedIncomingSetup(t *testing.T) {
	const nmi = "02:00:00:00:00:02"
	self, peer := testDevice(t, 1), testDevice(t, 2)
	active := map[string]*radioLink{nmi + "/incoming/7": {peer: radioPeer{NMI: nmi, Device: peer, ID: "7"}}}
	if shouldInitiate(self, peer, nmi, active, nil, time.Now(), localmesh.NANMaxConnections) {
		t.Fatal("an accepted incoming setup must keep the outbound attempt on hold")
	}
	clear(active)
	if !shouldInitiate(self, peer, nmi, active, nil, time.Now(), localmesh.NANMaxConnections) {
		t.Fatal("a cleared incoming setup must stop blocking outgoing eligibility")
	}
}

func TestCapturedNDPEventsStayOnOwnedNDI(t *testing.T) {
	const local = "e4:4a:e0:e5:ba:66"
	const peerNMI = "e4:4a:e0:e7:6f:cc"
	const peerNDI = "e4:4a:e0:e7:6f:cd"
	_, connected := parseEvent("<3>NAN-NDP-CONNECTED peer=" + peerNMI + " ndp_id=2 local_ndi=" + local + " peer_ndi=" + peerNDI + " interface_id=")
	active := map[string]*radioLink{peerNMI: {peer: radioPeer{Device: testDevice(t, 460), NMI: peerNMI}}}
	p, ok := connectedPeer(connected, local, active, localmesh.NANMaxConnections)
	if !ok || p.Device != testDevice(t, 460) || p.NDI != peerNDI || p.ID != "2" {
		t.Fatalf("owned connected path rejected: %+v %v", p, ok)
	}
	connected["local_ndi"] = "02:00:00:00:00:99"
	if _, ok := connectedPeer(connected, local, active, localmesh.NANMaxConnections); ok {
		t.Fatal("foreign NDI path adopted")
	}
	connected["local_ndi"] = local
	active[peerNMI] = &radioLink{peer: p}
	_, disconnected := parseEvent("<3>NAN-NDP-DISCONNECTED peer=" + peerNMI + " ndp_id=2 local_ndi=" + local + " peer_ndi=" + peerNDI + " reason=1 locally_generated=1, failure=0")
	if removal, ok := disconnectedPeer(disconnected, local, active); !ok || removal.ID != "2" {
		t.Fatalf("owned disconnect ignored: %+v %v", removal, ok)
	}
	disconnected["local_ndi"] = "02:00:00:00:00:99"
	if _, ok := disconnectedPeer(disconnected, local, active); ok {
		t.Fatal("foreign NDI disconnect removed owned path")
	}
}

func TestAuthenticatedRejoinRetriesAreBoundedAndStaggered(t *testing.T) {
	const lower = "02:00:00:00:00:01"
	const higher = "02:00:00:00:00:02"
	now := time.Now()
	device := testDevice(t, 1)
	for _, pair := range []struct {
		local, peer string
		min         time.Duration
	}{{lower, higher, 500 * time.Millisecond}, {higher, lower, 2 * time.Second}} {
		c := radioCandidate{device: device, quickRetries: 2}
		for i := 0; i < 2; i++ {
			c.observe(device, "7", pair.local, pair.peer, now)
			delay := c.retryDelay(pair.local, pair.peer)
			if delay < pair.min || delay >= pair.min+time.Second {
				t.Fatalf("early retry %d at %v", i, delay)
			}
		}
		if delay := c.retryDelay(pair.local, pair.peer); delay < 10*time.Second || delay >= time.Minute {
			t.Fatalf("exhausted retries got %v", delay)
		}
		c.quickRetries = 2
		c.observe(testDevice(t, 2), "7", pair.local, pair.peer, now)
		if delay := c.retryDelay(pair.local, pair.peer); delay < 10*time.Second {
			t.Fatalf("new identity inherited retries, got %v", delay)
		}
	}
}

func TestUnattributedRequestRequiresUniqueAuthenticatedNDIAndFreshDiscovery(t *testing.T) {
	now := time.Now()
	const nmi = "02:00:00:00:00:10"
	const ndi = "02:00:00:00:00:21"
	peer := testDevice(t, 2)
	c := radioCandidate{device: peer, verifiedNDI: ndi, seen: now}
	candidates := map[string]radioCandidate{nmi: c}
	links := map[string]*radioLink{}
	candidates["02:00:00:00:00:30"] = c
	noteUnattributedRequest(ndi, candidates, links, now)
	if candidates[nmi].faultPending {
		t.Fatal("ambiguous NDI scheduled a retry")
	}
	delete(candidates, "02:00:00:00:00:30")
	incoming := nmi + "/incoming/7"
	links[incoming] = &radioLink{peer: radioPeer{NMI: nmi}, healthy: true}
	noteUnattributedRequest(ndi, candidates, links, now)
	if candidates[nmi].faultPending {
		t.Fatal("healthy link was scheduled for retry")
	}
	delete(links, incoming)
	noteUnattributedRequest(ndi, candidates, links, now)
	c = candidates[nmi]
	links[incoming] = &radioLink{peer: radioPeer{NMI: nmi, ID: "7"}}
	if !c.faultPending || c.retryAfterDiscovery(now, nmi, links) {
		t.Fatal("pending incoming setup must finish before retry")
	}
	delete(links, incoming)
	if !c.retryAfterDiscovery(now.Add(time.Second), nmi, links) || c.retryAfterDiscovery(now.Add(2*time.Second), nmi, links) {
		t.Fatal("expected one retry after independent discovery and release of the previous attempt")
	}
	candidates[nmi] = c
	noteUnattributedRequest(ndi, candidates, links, now.Add(5*time.Second))
	if candidates[nmi].faultPending {
		t.Fatal("duplicate hint bypassed cooldown")
	}
	c.observe(testDevice(t, 3), "1", nmi, nmi, now)
	if c.verifiedNDI != "" || c.faultPending {
		t.Fatal("new device inherited the previous NDI")
	}
	candidates[nmi] = c
	noteUnattributedRequest(ndi, candidates, links, now)
	if candidates[nmi].faultPending {
		t.Fatal("unknown NDI scheduled a retry")
	}
}
