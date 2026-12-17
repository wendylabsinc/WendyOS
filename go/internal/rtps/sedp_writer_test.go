package rtps

import (
	"math"
	"slices"
	"testing"
)

func subscribeTestEndpoint(t *testing.T, p *Participant, id uint32) Endpoint {
	t.Helper()
	ep := Endpoint{GUID: GUID{Prefix: GUIDPrefix{1, 15, 99}, EntityID: id}, Topic: testTopic, Type: testType}
	if err := p.Subscribe(ep); err != nil {
		t.Fatal(err)
	}
	return ep
}

func TestSubscriptionHistorySynchronizesALatePeer(t *testing.T) {
	p := wireParticipant(t)
	subscribeTestEndpoint(t, p, 0x103)            // sequence 1 stays current
	retired := subscribeTestEndpoint(t, p, 0x203) // sequence 2
	subscribeTestEndpoint(t, p, 0x303)            // sequence 3 stays current
	p.Unsubscribe(retired.GUID)                   // sequence 4 withdraws 2
	meta, loc := listener(t)
	peer := GUIDPrefix{1, 15, 75}
	addPeer(t, p, peer, meta, loc)
	subs := readSubmessages(t, meta)
	data := ofKind(subs, subDATA, entitySEDPSubWriter)
	if len(data) != 2 || data[0].data.WriterSN != 1 || data[1].data.WriterSN != 3 {
		t.Fatalf("late peer did not receive only current subscriptions in order: %+v", data)
	}
	if got := gaps(t, subs, entityUnknown); !slices.Equal(got, [][2]SequenceNumber{{2, 2}}) {
		t.Fatalf("history gaps=%v", got)
	}
	hb := lastHeartbeat(t, subs, entitySEDPSubWriter)
	if hb.FirstSN != 1 || hb.LastSN != 4 {
		t.Fatalf("heartbeat range %d..%d", hb.FirstSN, hb.LastSN)
	}

	// A reader that ignored the undirected GAP asks for the missing sequence.
	p.handle(ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 2, []SequenceNumber{2}, 1), nil)
	reply := readSubmessages(t, meta)
	if got := gaps(t, reply, entitySEDPSubReader); !slices.Equal(got, [][2]SequenceNumber{{2, 2}}) {
		t.Fatalf("requested history gaps=%v", got)
	}
	lastHeartbeat(t, reply, entitySEDPSubWriter)
}

func TestSubscriptionAcknackReplaysDroppedAnnouncementAndWithdrawal(t *testing.T) {
	p := wireParticipant(t) // subscription reliability also works without Publish
	meta, loc := listener(t)
	peer := GUIDPrefix{1, 15, 76}
	addPeer(t, p, peer, meta, loc)
	retired := subscribeTestEndpoint(t, p, 0x103)
	subscribeTestEndpoint(t, p, 0x203)
	p.Unsubscribe(retired.GUID)
	readSubmessages(t, meta) // pretend DATA 2 and withdrawal 3 were lost
	request := ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 1, []SequenceNumber{1, 2, 3}, 1)
	p.handle(request, nil)
	subs := readSubmessages(t, meta)
	data := ofKind(subs, subDATA, entitySEDPSubWriter)
	if len(data) != 2 || data[0].data.WriterSN != 2 || data[1].data.WriterSN != 3 {
		t.Fatalf("replayed %v, want sequences 2 and 3", data)
	}
	if disposed, _ := discoveryDisposal(data[1].data); !disposed {
		t.Fatal("lost withdrawal was not replayed")
	}
	hb := lastHeartbeat(t, subs, entitySEDPSubWriter)
	if hb.FirstSN != 2 || hb.LastSN != 3 {
		t.Fatalf("heartbeat did not retire unavailable leading history: %+v", hb)
	}
	p.handle(request, nil)                                                                          // duplicate request count
	p.handle(ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 4, nil, 2), nil) // caught up
	if got := readSubmessages(t, meta); len(got) != 0 {
		t.Fatal("duplicate/up-to-date requests caused a feedback loop")
	}
	p.mu.Lock()
	p.removePeerLocked(peer)
	states := len(p.acks)
	p.mu.Unlock()
	if states != 0 {
		t.Fatalf("read-only participant retained %d departed peer ACK states", states)
	}
}

func TestSubscriptionHistoryAndReplayAreBounded(t *testing.T) {
	p := wireParticipant(t)
	keep := subscribeTestEndpoint(t, p, 0x103)
	for i := 0; i < maxWithdrawals+10; i++ {
		ep := subscribeTestEndpoint(t, p, uint32(i+2)<<8|3)
		p.Unsubscribe(ep.GUID)
	}
	if len(p.subHistory) != maxWithdrawals+1 || len(p.subWithdrawals) != maxWithdrawals || len(p.subAnnounce) != 1 {
		t.Fatalf("history=%d withdrawals=%d current=%d", len(p.subHistory), len(p.subWithdrawals), len(p.subAnnounce))
	}
	meta, loc := listener(t)
	peer := GUIDPrefix{1, 15, 77}
	addPeer(t, p, peer, meta, loc)
	readSubmessages(t, meta)
	missing := historySequenceNumbers(p.subHistory)
	p.handle(ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 1, missing, 1), nil)
	subs := readSubmessages(t, meta)
	if n := len(ofKind(subs, subDATA, entitySEDPSubWriter)); n != maxResendsPerAcknack {
		t.Fatalf("one request replayed %d DATA, want %d", n, maxResendsPerAcknack)
	}
	if n := len(ofKind(subs, subHEARTBEAT, entitySEDPSubWriter)); n != 1 {
		t.Fatalf("one request produced %d heartbeats, want 1", n)
	}
	if len(gaps(t, subs, entitySEDPSubReader)) == 0 {
		t.Fatal("evicted interior history was never declared unavailable")
	}
	// A reader can ask for what did not fit in the first bounded reply.
	next := missing[maxResendsPerAcknack]
	p.handle(ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, next, []SequenceNumber{next}, 2), nil)
	if got := ofKind(readSubmessages(t, meta), subDATA, entitySEDPSubWriter); len(got) != 1 || got[0].data.WriterSN != next {
		t.Fatalf("second request missed sequence %d", next)
	}
	p.Unsubscribe(keep.GUID)
	// Retained withdrawals are offered, never sent unsolicited.
	late, lateLoc := listener(t)
	addPeer(t, p, GUIDPrefix{1, 15, 78}, late, lateLoc)
	final := readSubmessages(t, late)
	if len(ofKind(final, subDATA, entitySEDPSubWriter)) != 0 {
		t.Fatal("late peer received retired subscriptions")
	}
	hb := lastHeartbeat(t, final, entitySEDPSubWriter)
	if hb.FirstSN != p.subWithdrawals[0] || hb.LastSN != p.subWithdrawals[len(p.subWithdrawals)-1] {
		t.Fatalf("heartbeat did not offer retained withdrawals: %+v", hb)
	}
}

// A shorter lease on our side can expire while the publisher still
// remembers our reader. A lost withdrawal must remain recoverable.
func TestSubscriptionWithdrawalAfterPeerRediscovery(t *testing.T) {
	p := wireParticipant(t)
	meta, loc := listener(t)
	peer := GUIDPrefix{1, 15, 85}
	addPeer(t, p, peer, meta, loc)
	ep := subscribeTestEndpoint(t, p, 0x103)
	p.Unsubscribe(ep.GUID)
	readSubmessages(t, meta) // the peer received the announcement but missed its withdrawal
	p.mu.Lock()
	p.removePeerLocked(peer)
	delete(p.lastReply, peer) // the reply cooldown has elapsed
	p.mu.Unlock()
	addPeer(t, p, peer, meta, loc)
	subs := readSubmessages(t, meta)
	hb := lastHeartbeat(t, subs, entitySEDPSubWriter)
	if hb.FirstSN != 2 || hb.LastSN != 2 || len(ofKind(subs, subDATA, entitySEDPSubWriter)) != 0 {
		t.Fatalf("want only an offer of withdrawal 2, got %+v", hb)
	}
	p.handle(ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 2, []SequenceNumber{2}, 1), nil)
	got := ofKind(readSubmessages(t, meta), subDATA, entitySEDPSubWriter)
	if len(got) != 1 || got[0].data.WriterSN != 2 {
		t.Fatal("withdrawal was not replayed")
	}
	if disposed, _ := discoveryDisposal(got[0].data); !disposed {
		t.Fatal("replayed a live subscription")
	}
}

func TestSubscriptionAcknackRateIsBounded(t *testing.T) {
	p := wireParticipant(t)
	subscribeTestEndpoint(t, p, 0x103)
	meta, loc := listener(t)
	peer := GUIDPrefix{1, 15, 77}
	addPeer(t, p, peer, meta, loc)
	readSubmessages(t, meta)

	// Request one announcement per reply so the burst fits in the UDP
	// receive queue even on Linux hosts with small default buffers.
	for count := uint32(1); count <= maxAcknackAnswersPerSecond+5; count++ {
		p.handle(ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 1, []SequenceNumber{1}, count), nil)
	}
	subs := readSubmessages(t, meta)
	if n := len(ofKind(subs, subDATA, entitySEDPSubWriter)); n != maxAcknackAnswersPerSecond {
		t.Fatalf("burst replayed %d DATA, want %d", n, maxAcknackAnswersPerSecond)
	}
	if n := len(ofKind(subs, subHEARTBEAT, entitySEDPSubWriter)); n != maxAcknackAnswersPerSecond {
		t.Fatalf("burst produced %d heartbeats, want %d", n, maxAcknackAnswersPerSecond)
	}
}

func TestSubscriptionAcknackRejectsUnknownPeersAndWrongEndpoints(t *testing.T) {
	p := wireParticipant(t)
	subscribeTestEndpoint(t, p, 0x103)
	meta, loc := listener(t)
	peer := GUIDPrefix{1, 15, 79}
	addPeer(t, p, peer, meta, loc)
	readSubmessages(t, meta)
	other := GUIDPrefix{1, 15, 80}
	p.handle(ackMessage(other, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 1, []SequenceNumber{1}, 1), nil)
	p.handle(ackMessage(peer, &other, entitySEDPSubReader, entitySEDPSubWriter, 1, []SequenceNumber{1}, 1), nil)
	p.handle(ackMessage(peer, &p.prefix, entitySEDPPubReader, entitySEDPSubWriter, 1, []SequenceNumber{1}, 1), nil)
	if got := readSubmessages(t, meta); len(got) != 0 {
		t.Fatal("invalid discovery requests received replies")
	}
	if len(p.acks) != 0 {
		t.Fatal("invalid discovery requests allocated ACK state")
	}
}

func TestSubscriptionAcknackRequiresValidRange(t *testing.T) {
	for _, base := range []SequenceNumber{0, -1, math.MaxInt64} {
		s := onlySubmessage(t, buildAcknackSet(entitySEDPSubReader, entitySEDPSubWriter, base, []SequenceNumber{base, base + 1}, 1))
		if _, err := ParseAcknack(s); err == nil {
			t.Errorf("accepted a two-bit request at %d", base)
		}
	}
}
