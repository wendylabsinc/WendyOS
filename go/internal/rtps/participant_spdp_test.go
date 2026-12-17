package rtps

import (
	"context"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Most discovery tests inject the decoded submessage without a UDP source.
func (p *Participant) handleSPDP(prefix GUIDPrefix, d *DataSubmessage) {
	p.handleSPDPFrom(prefix, d, nil)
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
		if got := p.spdpRepliesLocked(peer, meta, false, now); !slices.Equal(got, meta) {
			t.Fatalf("initial reply lost its discovery address: %v", got)
		}
		if got := p.spdpRepliesLocked(peer, meta, true, now.Add(spdpRetryDelay/2)); len(got) != 0 {
			t.Fatalf("immediate echo triggered a retry: %v", got)
		}
		got := p.spdpRepliesLocked(peer, meta, true, now.Add(spdpRetryDelay))
		if pinned && !slices.Equal(got, []Locator{group}) {
			t.Fatalf("retry should use the pinned discovery group, got %v", got)
		}
		if !pinned && len(got) != 0 {
			t.Fatalf("retry used an unpinned interface: %v", got)
		}
		if got := p.spdpRepliesLocked(peer, meta, true, now.Add(time.Second)); len(got) != 0 {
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

func TestParticipant_SPDPBoundsMetatrafficLocators(t *testing.T) {
	p := wireParticipant(t)
	peer := GUIDPrefix{1, 15, 99}
	var locators []Locator
	for range maxReaderLocators - 1 {
		_, loc := listener(t)
		locators = append(locators, loc)
	}
	last, boundary := listener(t)
	locators = append(locators, boundary)
	extra, overflow := listener(t)
	// Invalid and duplicate entries must not consume the budget.
	advertised := append([]Locator{{}, locators[0]}, locators...)
	p.handleSPDP(peer, spdpData(peer, 90, append(advertised, overflow)...))
	if got := p.peers[peer]; !slices.Equal(got, locators) {
		t.Fatalf("retained %d metatraffic locators, want the first %d distinct usable addresses", len(got), len(locators))
	}
	subscribeTestEndpoint(t, p, 0x103)
	readSubmessages(t, last) // drain initial discovery and announcement
	p.handle(ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 1, []SequenceNumber{1}, 1), nil)
	if got := ofKind(readSubmessages(t, last), subDATA, entitySEDPSubWriter); len(got) != 1 {
		t.Fatalf("last retained locator received %d subscription replays, want 1", len(got))
	}
	if got := readSubmessages(t, extra); len(got) != 0 {
		t.Fatalf("overflow locator received %d discovery submessages", len(got))
	}
}

func TestParticipant_SPDPReachesAdvertisedSourceBeyondLimit(t *testing.T) {
	p := wireParticipant(t)
	subscribeTestEndpoint(t, p, 0x103)
	peer := GUIDPrefix{1, 15, 88}
	var advertised []Locator
	for range maxReaderLocators {
		_, loc := listener(t)
		advertised = append(advertised, loc)
	}
	active, loc := listener(t)
	advertised = append(advertised, loc)
	src := active.LocalAddr().(*net.UDPAddr)
	spdp := spdpData(peer, 90, advertised...)
	p.handle(buildMessage(peer, buildData(entitySPDPReader, entitySPDPWriter, 1, spdp.Payload)), src)
	p.handle(buildMessage(peer, buildHeartbeat(entitySEDPPubReader, entitySEDPPubWriter, 1, 1, 1, false)), src)
	msgs := readSubmessages(t, active)
	acks := ofKind(msgs, subACKNACK, 0)
	if len(ofKind(msgs, subDATA, entitySPDPWriter)) != 1 || len(ofKind(msgs, subDATA, entitySEDPSubWriter)) != 1 || len(acks) != 1 {
		t.Fatalf("advertised source after %d silent locators missed discovery, subscription sync or ACKNACK: %v", maxReaderLocators, msgs)
	}
	ack, err := ParseAcknack(acks[0].sub)
	if err != nil || !slices.Contains(ack.Missing, 1) {
		t.Fatalf("expected request for publication 1, got %v, %v", ack, err)
	}
	ep := Endpoint{GUID: GUID{Prefix: peer, EntityID: 0x102}, Topic: "rt/front", Type: "sensor_msgs::msg::dds_::Image_"}
	p.handle(buildMessage(peer, buildData(entitySEDPPubReader, entitySEDPPubWriter, 1, publicationData(ep, 1).Payload)), src)
	if got := p.Endpoints(); len(got) != 1 || got[0].GUID != ep.GUID {
		t.Fatalf("camera was not discovered: %v", got)
	}
	if stats := p.Stats(); stats.SPDPRepliesSent != maxReaderLocators || stats.AcksSent != maxReaderLocators {
		t.Fatalf("discovery fanout exceeded its limit: %+v", stats)
	}
}

func TestParticipant_SPDPTriesRemainingAdvertisedLocators(t *testing.T) {
	for _, mode := range []string{"separate send socket", "unknown source"} {
		t.Run(mode, func(t *testing.T) {
			p := wireParticipant(t)
			peer := GUIDPrefix{1, 15, 88}
			sender, _ := listener(t)
			var src *net.UDPAddr
			if mode == "separate send socket" {
				src = sender.LocalAddr().(*net.UDPAddr)
			}
			var advertised []Locator
			for range 3 * maxReaderLocators {
				_, loc := listener(t)
				advertised = append(advertised, loc)
			}
			active, loc := listener(t)
			advertised = append(advertised, loc)
			alias := advertised[0]
			alias.Addr[0] = 1 // same UDPv4 address, different unused octets
			spdp := spdpData(peer, 90, append([]Locator{alias}, advertised...)...)
			packet := buildMessage(peer, buildData(entitySPDPReader, entitySPDPWriter, 1, spdp.Payload))
			tried := map[Locator]bool{}
			for i := range 4 {
				if i != 0 {
					p.lastReply[peer] = time.Now().Add(-announceInterval)
				}
				p.handle(packet, src)
				window := slices.Clone(p.peers[peer])
				for _, l := range window {
					tried[l] = true
				}
				p.handle(packet, src)
				if len(window) != maxReaderLocators || !slices.Equal(window, p.peers[peer]) || p.Stats().SPDPRepliesSent != int64((i+1)*maxReaderLocators) {
					t.Fatalf("announcement %d changed the window during cooldown or broke the reply limit", i+1)
				}
				if src != nil {
					// The same announcement from another interface must not
					// rewind discovery before we reach the later addresses.
					other, _ := advertised[maxReaderLocators].UDPAddr()
					p.handle(packet, other)
				}
			}
			p.handle(buildMessage(peer, buildHeartbeat(entitySEDPPubReader, entitySEDPPubWriter, 1, 1, 1, false)), src)
			msgs := readSubmessages(t, active)
			if len(tried) != len(advertised) || len(ofKind(msgs, subDATA, entitySPDPWriter)) == 0 || len(ofKind(msgs, subACKNACK, 0)) != 1 {
				t.Fatalf("tried %d of %d addresses, final listener received %v", len(tried), len(advertised), msgs)
			}
			if got := readSubmessages(t, sender); len(got) != 0 {
				t.Fatalf("sent discovery traffic to an unadvertised source: %v", got)
			}
		})
	}
}

func TestParticipant_SPDPPreservesActiveDiscoveryRoute(t *testing.T) {
	for _, mode := range []string{"replay requested", "acknowledged"} {
		t.Run(mode, func(t *testing.T) {
			p := wireParticipant(t)
			subscribeTestEndpoint(t, p, 0x103)
			peer := GUIDPrefix{1, 15, 88}
			var advertised []Locator
			for range maxReaderLocators - 1 {
				_, loc := listener(t)
				advertised = append(advertised, loc)
			}
			active, last := listener(t)
			_, next := listener(t)
			advertised = append(advertised, last, next)
			sender, _ := listener(t)
			src := sender.LocalAddr().(*net.UDPAddr)
			d := spdpData(peer, 90, advertised...)
			packet := buildMessage(peer, buildData(entitySPDPReader, entitySPDPWriter, 1, d.Payload))
			request := func(count uint32) {
				p.handle(ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 1, []SequenceNumber{1}, count), src)
			}
			synctest.Test(t, func(t *testing.T) {
				p.handle(packet, src)
				time.Sleep(5 * time.Second)
				if mode == "acknowledged" {
					p.handle(ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 2, nil, 1), src)
				} else {
					request(1)
				}
				time.Sleep(announceInterval - 5*time.Second)
				p.handle(packet, src)
				request(2)
				if !slices.Contains(p.peers[peer], last) {
					t.Fatal("lost the active route during discovery")
				}
				// Repeating the same request cannot indefinitely pin this route.
				for i := range 3 {
					time.Sleep(announceInterval)
					p.handle(packet, src)
					if slices.Contains(p.peers[peer], next) {
						return
					}
					request(uint32(i + 3))
				}
				t.Fatal("never tried the other listener after discovery stopped making progress")
			})
			if got := ofKind(readSubmessages(t, active), subDATA, entitySEDPSubWriter); len(got) < 2 {
				t.Fatalf("active listener missed subscription replay, received %d announcements", len(got))
			}
		})
	}
}
