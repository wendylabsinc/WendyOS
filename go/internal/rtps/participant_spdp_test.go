package rtps

import (
	"context"
	"net"
	"slices"
	"sync"
	"testing"
	"time"
)

// Tests that inject packets directly default to the unicast receive path.
func (p *Participant) handle(pkt []byte, src *net.UDPAddr) {
	p.handleDatagram(pkt, src, false)
}

func (p *Participant) handleSPDP(prefix GUIDPrefix, d *DataSubmessage) {
	p.handleSPDPAnnouncement(prefix, d, false)
}

// These peers use only loopback unicast sockets: no external DDS graph or
// multicast availability is required to reproduce the discovery feedback.
func newSPDPLoopbackPeer(t *testing.T, id byte) *Participant {
	t.Helper()
	sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sock.Close() })
	p := newParticipant(Config{})
	p.ucast, p.local, p.prefix = sock, net.IPv4(127, 0, 0, 1), GUIDPrefix{id}
	return p
}

func TestParticipant_SPDPDiscoveryDoesNotAmplifyReplies(t *testing.T) {
	a, b := newSPDPLoopbackPeer(t, 1), newSPDPLoopbackPeer(t, 2)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); a.readLoop(ctx, a.ucast, false) }()
	go func() { defer wg.Done(); b.readLoop(ctx, b.ucast, false) }()
	defer func() {
		cancel()
		_ = a.Close()
		_ = b.Close()
		wg.Wait()
	}()

	// One initial announcement must complete mutual discovery and then stop.
	// Previously each reply provoked another, producing thousands of packets
	// in this window even when neither participant published application data.
	a.sendTo(b.ucast.LocalAddr().(*net.UDPAddr), a.spdpDatagram())
	deadline := time.Now().Add(time.Second)
	for a.Stats().SPDPAnnounces+b.Stats().SPDPAnnounces < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if got := a.Stats().SPDPAnnounces + b.Stats().SPDPAnnounces; got != 3 {
		t.Fatalf("one announcement produced %d received SPDP packets; want bounded three-packet discovery", got)
	}
	if a.Stats().PeersSeen != 1 || b.Stats().PeersSeen != 1 {
		t.Fatalf("mutual discovery failed: a=%+v b=%+v", a.Stats(), b.Stats())
	}
}

func TestParticipant_SPDPRepliesWhenPeerLocatorChanges(t *testing.T) {
	p := newSPDPLoopbackPeer(t, 1)
	first, moved := newSPDPLoopbackPeer(t, 2), newSPDPLoopbackPeer(t, 2)
	announce := func(remote *Participant) []Locator {
		t.Helper()
		locator := udpv4Locator(remote.local, remote.ucast.LocalAddr().(*net.UDPAddr).Port)
		b := newPLBuilder()
		b.addLocator(pidMetatrafficUnicastLocator, locator)
		p.handleSPDP(remote.prefix, &DataSubmessage{Payload: b.finish()})
		return []Locator{locator}
	}
	readReply := func(remote *Participant, want bool) {
		t.Helper()
		wait := 200 * time.Millisecond
		if !want {
			wait = 30 * time.Millisecond
		}
		if err := remote.ucast.SetReadDeadline(time.Now().Add(wait)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 4096)
		n, _, err := remote.ucast.ReadFromUDP(buf)
		if !want {
			if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
				t.Fatalf("unchanged peer received another reply: bytes=%d err=%v", n, err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		msg, err := ParseMessage(buf[:n])
		if err != nil || msg.Prefix != p.prefix || len(msg.Submessages) != 1 {
			t.Fatalf("invalid SPDP reply: message=%+v err=%v", msg, err)
		}
		data, err := ParseData(msg.Submessages[0])
		if err != nil || data.WriterID != entitySPDPWriter {
			t.Fatalf("reply was not a participant announcement: data=%+v err=%v", data, err)
		}
	}

	announce(first)
	readReply(first, true)
	announce(first)
	readReply(first, false)
	// Main limits replies even when a peer changes locators. Allow a new reply
	// after the cooldown, preserving protection against locator churn.
	p.lastReply[first.prefix] = time.Now().Add(-announceInterval)
	wantLocators := announce(moved)
	readReply(moved, true)
	announce(moved)
	readReply(moved, false)
	if !slices.Equal(p.peers[first.prefix], wantLocators) || p.Stats().PeersSeen != 1 {
		t.Fatalf("locator refresh changed peer identity or retained stale endpoint: peers=%v stats=%+v", p.peers, p.Stats())
	}
}

func TestLoopbackPeerCanRecoverOneMissedSPDPReply(t *testing.T) {
	p := publishingParticipant(t)
	if _, err := p.NewWriter(Publication{Topic: testTopic, Type: testType}); err != nil {
		t.Fatal(err)
	}
	peer, loc := listener(t)
	prefix := GUIDPrefix{1, 15, 73}
	d := spdpData(prefix, 90, loc)
	p.handleSPDP(prefix, d)

	// Discard the first exchange. The peer keeps announcing, but sends
	// no endpoints. Both receive loops can see the next announcement.
	readSubmessages(t, peer)
	p.lastReply[prefix] = time.Now().Add(-spdpRetryDelay)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() { p.handleSPDP(prefix, d) })
	}
	wg.Wait()
	subs := readSubmessages(t, peer)
	if len(subs) != 1 || subs[0].data == nil || subs[0].data.WriterID != entitySPDPWriter {
		t.Fatalf("want one participant announcement without a topic replay, got %+v", subs)
	}
	p.lastReply[prefix] = time.Now().Add(-time.Second)
	p.handleSPDP(prefix, d)
	if got := p.Stats().SPDPRepliesSent; got != 2 {
		t.Fatalf("sent %d replies, want the first reply and one retry", got)
	}
}

func TestReadOnlyParticipantRetriesOnLoopback(t *testing.T) {
	p := wireParticipant(t)
	peer, loc := listener(t)
	prefix := GUIDPrefix{1, 15, 75}
	d := spdpData(prefix, 90, loc)
	p.handleSPDP(prefix, d)
	p.lastReply[prefix] = time.Now().Add(-spdpRetryDelay)
	p.handleSPDP(prefix, d)
	replies := ofKind(readSubmessages(t, peer), subDATA, entitySPDPWriter)
	if len(replies) != 2 || replies[1].data.WriterSN <= replies[0].data.WriterSN {
		t.Fatal("expected a fresh participant announcement after the missed reply")
	}
}

func TestLocalDiscoveryRetriesSharedPort(t *testing.T) {
	// A localhost-only Fast DDS peer advertises its interface addresses,
	// listens on one wildcard port and sends from a different socket.
	p := wireParticipant(t)
	peer, err := p.listenUnicast(true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	port := peer.LocalAddr().(*net.UDPAddr).Port
	sender, _ := listener(t)
	from := sender.LocalAddr().(*net.UDPAddr)
	prefix := GUIDPrefix{1, 15, 76}
	a := udpv4Locator(net.IPv4(192, 0, 2, 1), port)
	b := udpv4Locator(net.IPv4(198, 51, 100, 1), port)
	d := spdpData(prefix, 90, a, b)
	packet := buildMessage(prefix, buildData(entitySPDPReader, entitySPDPWriter, 1, d.Payload))

	// Miss the initial reply without sending any traffic to the example IPs.
	if err := p.ucast.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	p.handle(packet, from)
	if err := p.ucast.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}

	p.lastReply[prefix] = time.Now().Add(-spdpRetryDelay)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { p.handle(packet, from) })
	}
	wg.Wait()
	p.lastReply[prefix] = time.Now().Add(-time.Second)
	p.handle(packet, from)
	got := ofKind(readSubmessages(t, peer), subDATA, entitySPDPWriter)
	if len(got) != 1 || p.Stats().SPDPRepliesSent != 1 {
		t.Fatalf("want one quick loopback discovery retry, got %d at the listener, stats=%+v", len(got), p.Stats())
	}
	if !slices.Equal(p.peers[prefix], []Locator{a, b}) {
		t.Fatalf("retry changed advertised addresses: %v", p.peers[prefix])
	}
}

func TestLocalDiscoveryRetryScope(t *testing.T) {
	p := wireParticipant(t)
	port := spdpMulticastPort(p.cfg.DomainID) + 12
	a := udpv4Locator(net.IPv4(192, 0, 2, 1), port)
	b := udpv4Locator(net.IPv4(198, 51, 100, 1), port)
	local := udpv4Locator(p.local, port)
	alias := udpv4Locator(net.IPv4(127, 0, 0, 2), port)
	next := udpv4Locator(net.IPv4(198, 51, 100, 1), port+2)
	pair := func(port int) []Locator {
		x, y := a, b
		x.Port, y.Port = uint32(port), uint32(port)
		return []Locator{x, y}
	}
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, tc := range []struct {
		name   string
		meta   []Locator
		direct bool
		want   []Locator
	}{
		{"one interface", []Locator{a}, true, []Locator{local}},
		{"explicit address", []Locator{alias}, true, []Locator{alias}},
		{"multiple addresses", []Locator{a, b}, true, []Locator{local}},
		{"not local unicast", []Locator{a, b}, false, nil},
		{"different ports", []Locator{a, next}, true, nil},
		{"data port", pair(port + 1), true, nil},
		{"other domain", pair(port + domainIDGain), true, nil},
		{"multicast port", pair(spdpMulticastPort(p.cfg.DomainID)), true, nil},
	} {
		prefix := GUIDPrefix{1, 15, byte(i + 1)}
		if got := p.spdpRepliesLocked(prefix, tc.meta, false, tc.direct, now); !slices.Equal(got, tc.meta) {
			t.Fatalf("%s: first reply changed: %v", tc.name, got)
		}
		if got := p.spdpRepliesLocked(prefix, tc.meta, true, tc.direct, now.Add(spdpRetryDelay/2)); len(got) != 0 {
			t.Fatalf("%s: immediate echo triggered %v", tc.name, got)
		}
		if got := p.spdpRepliesLocked(prefix, tc.meta, true, tc.direct, now.Add(spdpRetryDelay)); !slices.Equal(got, tc.want) {
			t.Fatalf("%s: retry = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestWiderDiscoveryRetryStaysOnLoopback(t *testing.T) {
	p := newParticipant(Config{DomainID: 48})
	p.local = net.IPv4(127, 0, 0, 1)
	meta := []Locator{udpv4Locator(net.IPv4(192, 0, 2, 1), 19412)}
	group := udpv4Locator(net.ParseIP(spdpMulticastAddr), spdpMulticastPort(48))
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, pinned := range []bool{false, true} {
		p.loopbackMulticast = pinned
		peer := GUIDPrefix{1, 15, byte(id)}
		if got := p.spdpRepliesLocked(peer, meta, false, false, now); !slices.Equal(got, meta) {
			t.Fatalf("initial reply lost its discovery address: %v", got)
		}
		if got := p.spdpRepliesLocked(peer, meta, true, false, now.Add(spdpRetryDelay/2)); len(got) != 0 {
			t.Fatalf("immediate echo triggered a retry: %v", got)
		}
		got := p.spdpRepliesLocked(peer, meta, true, false, now.Add(spdpRetryDelay))
		if pinned && !slices.Equal(got, []Locator{group}) {
			t.Fatalf("retry should use the pinned discovery group, got %v", got)
		}
		if !pinned && len(got) != 0 {
			t.Fatalf("retry used an unpinned interface: %v", got)
		}
		if got := p.spdpRepliesLocked(peer, meta, true, false, now.Add(time.Second)); len(got) != 0 {
			t.Fatalf("extra discovery retry: %v", got)
		}
	}
}

func TestLoopbackSPDPStillSuppressesReplies(t *testing.T) {
	_, loc := listener(t)
	_, other := listener(t)
	prefix := GUIDPrefix{1, 15, 74}
	for _, name := range []string{"publication", "subscription", "moved", "expired", "wired"} {
		t.Run(name, func(t *testing.T) {
			p := publishingParticipant(t)
			if name == "wired" {
				p.local = net.IPv4(192, 0, 2, 1)
			}
			d := spdpData(prefix, 90, loc)
			p.handleSPDP(prefix, d)
			switch name {
			case "publication":
				p.noteSEDPReceived(prefix, entitySEDPPubWriter, 1)
			case "subscription":
				p.markSubscriptionReceived(prefix, 1)
			case "moved":
				d = spdpData(prefix, 90, other)
			case "expired":
				p.mu.Lock()
				p.removePeerLocked(prefix)
				p.mu.Unlock()
			}
			p.lastReply[prefix] = time.Now().Add(-time.Second)
			p.handleSPDP(prefix, d)
			if got := p.Stats().SPDPRepliesSent; got != 1 {
				t.Fatalf("sent %d replies, want only the initial reply", got)
			}
		})
	}
}
