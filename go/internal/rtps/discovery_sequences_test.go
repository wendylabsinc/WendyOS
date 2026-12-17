package rtps

import (
	"encoding/binary"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func discoveryHeartbeat(t *testing.T, first, last SequenceNumber) Submessage {
	t.Helper()
	return onlySubmessage(t, buildHeartbeat(entitySEDPPubReader, entitySEDPPubWriter, first, last, 1, false))
}
func requestedDiscovery(t *testing.T, receiver *net.UDPConn) []SequenceNumber {
	t.Helper()
	acks := publicationRequests(t, receiver)
	if len(acks) != 1 {
		t.Fatalf("got %d requests, want one", len(acks))
	}
	return acks[0].Missing
}

func assertDiscoverySilent(t *testing.T, p *Participant, peer GUIDPrefix, hb Submessage) {
	t.Helper()
	before := p.Stats().AcksSent
	for range 20 {
		p.handleHeartbeat(peer, hb, nil)
	}
	if p.Stats().AcksSent != before {
		t.Fatal("complete discovery re-requested known history")
	}
}

func TestDiscoveryRecoversEarlierAnnouncements(t *testing.T) {
	p := wireParticipant(t)
	receiver, loc := listener(t)
	peer := GUIDPrefix{1, 15, 99}
	p.peers[peer] = []Locator{loc}
	receive := func(sn SequenceNumber) {
		ep := Endpoint{GUID: GUID{Prefix: peer, EntityID: uint32(sn)<<8 | 0x02}, Topic: "rt/camera", Type: "sensor_msgs::msg::dds_::Image_"}
		d := publicationData(ep, sn)
		p.handle(buildMessage(peer, buildData(entitySEDPPubReader, entitySEDPPubWriter, sn, d.Payload)), nil)
	}
	receive(10)
	hb := discoveryHeartbeat(t, 1, 10)
	p.handleHeartbeat(peer, hb, nil)
	if got := requestedDiscovery(t, receiver); !slices.Equal(got, []SequenceNumber{1, 2, 3, 4, 5, 6, 7, 8, 9}) {
		t.Fatalf("missing history not requested: %v", got)
	}
	for _, sn := range []SequenceNumber{8, 3, 1, 9, 2, 7, 4, 6, 5} {
		receive(sn)
	}
	if len(p.Endpoints()) != 10 {
		t.Fatalf("only %d endpoints recovered", len(p.Endpoints()))
	}
	assertDiscoverySilent(t, p, peer, hb)
	p.mu.Lock()
	p.removePeerLocked(peer)
	p.mu.Unlock()
	p.handleHeartbeat(peer, hb, receiver.LocalAddr().(*net.UDPAddr))
	if len(requestedDiscovery(t, receiver)) != 10 {
		t.Fatal("expired peer retained acknowledgement history")
	}
}

func discoveryGap(order binary.ByteOrder, start, base SequenceNumber, bits uint32, bitmap ...uint32) Submessage {
	b := make([]byte, 28+4*len(bitmap))
	binary.BigEndian.PutUint32(b[:4], entitySEDPPubReader)
	binary.BigEndian.PutUint32(b[4:8], entitySEDPPubWriter)
	put := func(off int, sn SequenceNumber) {
		order.PutUint32(b[off:off+4], uint32(sn>>32))
		order.PutUint32(b[off+4:off+8], uint32(sn))
	}
	put(8, start)
	put(16, base)
	order.PutUint32(b[24:28], bits)
	for i, v := range bitmap {
		order.PutUint32(b[28+4*i:32+4*i], v)
	}
	return Submessage{Kind: subGAP, Endian: order, Body: b}
}

func TestDiscoveryGapAndSparseReplay(t *testing.T) {
	for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		p := wireParticipant(t)
		receiver, loc := listener(t)
		peer := GUIDPrefix{1, 15, 98}
		p.peers[peer] = []Locator{loc}
		p.noteSEDPReceived(peer, entitySEDPPubWriter, 10)
		// Missing/disposed history 1,2,3,7,9 cannot be retransmitted.
		gap, err := ParseGap(discoveryGap(order, 1, 3, 7, 0x8a000000))
		if err != nil {
			t.Fatal(err)
		}
		p.handleDiscoveryGap(peer, gap)
		hb := discoveryHeartbeat(t, 1, 10)
		p.handleHeartbeat(peer, hb, nil)
		if got := requestedDiscovery(t, receiver); !slices.Equal(got, []SequenceNumber{4, 5, 6, 8}) {
			t.Fatalf("requested received/gapped history: %v", got)
		}
		for _, sn := range []SequenceNumber{8, 6, 5, 4} {
			p.noteSEDPReceived(peer, entitySEDPPubWriter, sn)
		}
		assertDiscoverySilent(t, p, peer, hb)
	}
}

func TestDiscoveryReplayWindowAndHistoryTrimming(t *testing.T) {
	p := wireParticipant(t)
	receiver, loc := listener(t)
	peer := GUIDPrefix{1, 15, 97}
	p.peers[peer] = []Locator{loc}
	hb := discoveryHeartbeat(t, 300, 600)
	p.noteSEDPReceived(peer, entitySEDPPubWriter, 600)
	p.handleHeartbeat(peer, hb, nil)
	got := requestedDiscovery(t, receiver)
	if len(got) != 256 || got[0] != 300 || got[255] != 555 {
		t.Fatalf("bad bounded replay: %v", got)
	}
	for sn := SequenceNumber(555); sn >= 300; sn-- {
		p.noteSEDPReceived(peer, entitySEDPPubWriter, sn)
	}
	p.handleHeartbeat(peer, hb, nil)
	got = requestedDiscovery(t, receiver)
	if len(got) != 44 || got[0] != 556 || got[43] != 599 {
		t.Fatalf("bad remaining replay: %v", got)
	}
	// The publisher retires the remaining history.
	assertDiscoverySilent(t, p, peer, discoveryHeartbeat(t, 600, 600))
}

func TestDiscoveryRejectsInvalidGap(t *testing.T) {
	for _, s := range []Submessage{
		discoveryGap(binary.LittleEndian, 0, 2, 0),
		discoveryGap(binary.LittleEndian, 3, 2, 0),
		discoveryGap(binary.LittleEndian, 1, 2, 257),
		discoveryGap(binary.LittleEndian, 1, 2, 32),
		discoveryGap(binary.LittleEndian, 1, 1<<63-1, 2, 0xc0000000),
	} {
		if _, err := ParseGap(s); err == nil {
			t.Fatal("accepted malformed GAP")
		}
	}
}

func TestDiscoveryGapDestination(t *testing.T) {
	p := wireParticipant(t)
	peer := GUIDPrefix{1, 15, 96}
	gap := discoveryGap(binary.LittleEndian, 1, 11, 0)
	data := buildSubmessage(subGAP, 0, gap.Body)
	p.handle(buildMessage(peer, buildInfoDst(GUIDPrefix{9}), data), nil)
	key := writerKey{prefix: peer, entity: entitySEDPPubWriter}
	if p.sedpSeen[key] != nil {
		t.Fatal("accepted GAP directed at another participant")
	}
	p.handle(buildMessage(peer, buildInfoDst(p.prefix), data), nil)
	if _, missing := p.sedpSeen[key].firstMissing(1, 10); missing {
		t.Fatal("ignored our GAP")
	}
}

func TestDiscoverySequenceBookkeepingBounded(t *testing.T) {
	var s discoverySequences
	for sn := SequenceNumber(2); sn < 2000; sn += 2 {
		s.add(sn, sn)
	}
	if len(s.ranges) > maxDiscoveryRanges {
		t.Fatal("unbounded sparse sequence tracking")
	}
	if sn, missing := s.firstMissing(1, 2000); !missing || sn != 1 {
		t.Fatal("forgot earliest hole")
	}
	s.add(1, 2000)
	if len(s.ranges) != 1 {
		t.Fatal("contiguous recovery did not compact")
	}
	if _, missing := s.firstMissing(1, 2000); missing {
		t.Fatal("complete interval still missing")
	}
	s.add(1<<63-1, 1<<63-1)
	if _, missing := s.firstMissing(1<<63-1, 1<<63-1); missing {
		t.Fatal("maximum sequence overflow")
	}
}

func TestDiscoveryBeforeSPDPExpires(t *testing.T) {
	p := wireParticipant(t)
	peer := GUIDPrefix{1, 15, 96}
	gap := discoveryGap(binary.LittleEndian, 1, 11, 0)
	p.handle(buildMessage(peer, buildSubmessage(subGAP, 0, gap.Body)), nil)
	key := writerKey{prefix: peer, entity: entitySEDPPubWriter}
	if p.sedpSeen[key] == nil || p.peerExpiry[peer].IsZero() {
		t.Fatal("discovery history without SPDP needs a lease")
	}
	p.expirePeersLocked(p.peerExpiry[peer].Add(time.Second))
	if p.sedpSeen[key] != nil {
		t.Fatal("expired discovery history retained")
	}
}

func TestDiscoveryUsesDestinationForDataAndHeartbeat(t *testing.T) {
	p := wireParticipant(t)
	peer := GUIDPrefix{1, 15, 97}
	ep := Endpoint{GUID: GUID{Prefix: peer, EntityID: 0x102}, Topic: "rt/test", Type: "Image"}
	d := publicationData(ep, 1)
	data := buildData(entitySEDPPubReader, entitySEDPPubWriter, 1, d.Payload)
	heartbeat := buildHeartbeat(entitySEDPPubReader, entitySEDPPubWriter, 1, 2, 1, false)
	key := writerKey{prefix: peer, entity: entitySEDPPubWriter}
	p.handle(buildMessage(peer, buildInfoDst(GUIDPrefix{99}), data, heartbeat), nil)
	if p.sedpSeen[key] != nil || len(p.Endpoints()) != 0 {
		t.Fatal("processed discovery directed to another participant")
	}
	p.handle(buildMessage(peer, buildInfoDst(GUIDPrefix{99}), data, buildInfoDst(p.prefix), data), nil)
	if len(p.Endpoints()) != 1 || p.sedpSeen[key] == nil {
		t.Fatal("did not resume discovery after our INFO_DST")
	}
}

func TestDiscoveryPacesRetriesWithoutDelayingProgress(t *testing.T) {
	p := wireParticipant(t)
	receiver, loc := listener(t)
	peer := GUIDPrefix{1, 15, 37}
	p.peers[peer] = []Locator{loc}
	p.noteSEDPReceived(peer, entitySEDPPubWriter, 3)
	hb := discoveryHeartbeat(t, 1, 3)
	for range 20 {
		p.handleHeartbeat(peer, hb, nil)
	}
	if got := p.Stats().AcksSent; got != 1 {
		t.Fatalf("repeated heartbeat sent %d requests", got)
	}
	p.mu.Lock()
	state := p.sedpSeen[writerKey{prefix: peer, entity: entitySEDPPubWriter}]
	state.lastRequest = state.lastRequest.Add(-acknackInterval)
	p.mu.Unlock()
	p.handleHeartbeat(peer, hb, nil)
	p.noteSEDPReceived(peer, entitySEDPPubWriter, 1)
	p.handleHeartbeat(peer, hb, nil)
	acks := publicationRequests(t, receiver)
	if len(acks) != 3 || !slices.Equal(acks[0].Missing, []SequenceNumber{1, 2}) || !slices.Equal(acks[1].Missing, acks[0].Missing) || !slices.Equal(acks[2].Missing, []SequenceNumber{2}) {
		t.Fatalf("initial, retry and progress requests: %+v", acks)
	}
}

func TestDiscoveryRecoversAfterLostPublicationAndReplay(t *testing.T) {
	writer, reader := publishingParticipant(t), wireParticipant(t)
	read := func(p *Participant) []byte {
		t.Helper()
		if err := p.ucast.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 4096)
		n, _, err := p.ucast.ReadFromUDP(buf)
		if err != nil {
			t.Fatalf("waiting for discovery traffic at %x: %v", p.prefix, err)
		}
		return buf[:n]
	}
	writer.handle(reader.spdpDatagram(), nil)
	reader.handle(read(reader), nil)
	writer.handle(read(writer), nil)
	w, err := writer.NewWriter(Publication{Topic: "rt/camera", Type: "sensor_msgs::msg::dds_::Image_"})
	if err != nil {
		t.Fatal(err)
	}

	// Drop the original publication and its first replay, but deliver both
	// heartbeats. No periodic announcement will rescue the second request.
	for range 2 {
		msg, err := ParseMessage(read(reader))
		if err != nil || len(msg.Submessages) != 1 || msg.Submessages[0].Kind != subDATA {
			t.Fatalf("expected a publication to drop, got %+v, %v", msg, err)
		}
		reader.handle(read(reader), nil)
		writer.handle(read(writer), nil)
	}
	reader.handle(read(reader), nil)
	if eps := reader.Endpoints(); len(eps) != 1 || eps[0].GUID != w.GUID() {
		t.Fatalf("did not recover camera from replay: %+v", eps)
	}
}

func TestDiscoveryCoalescesEarlyHeartbeats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newParticipant(Config{})
		key := writerKey{prefix: GUIDPrefix{18}, entity: entitySEDPPubWriter}
		beat := func(last SequenceNumber) {
			p.handleHeartbeat(key.prefix, discoveryHeartbeat(t, 1, last), nil)
		}
		check := func(want uint32) {
			t.Helper()
			synctest.Wait()
			p.mu.Lock()
			defer p.mu.Unlock()
			if got := p.ackCount[key]; got != want {
				t.Fatalf("got %d requests, want %d", got, want)
			}
		}
		beat(1)
		time.Sleep(acknackInterval - time.Nanosecond)
		for range 20 {
			beat(1)
		}
		check(1)
		time.Sleep(time.Nanosecond)
		check(2)
		// If the retry itself loses DATA, its final heartbeat must not
		// keep feeding a request/reply loop while the peer is otherwise idle.
		beat(1)
		time.Sleep(2 * acknackInterval)
		check(2)
		beat(1)
		check(3)

		// A new publication arrives during the cooldown. The reader must
		// remember the wider range, even if an older heartbeat arrives last.
		beat(3)
		beat(1)
		p.noteSEDPReceived(key.prefix, key.entity, 1)
		p.handle(buildMessage(key.prefix, buildGap(entitySEDPPubReader, key.entity, 2, 2)), nil)
		time.Sleep(acknackInterval)
		check(4)
		if got := p.sedpSeen[key].lastBase; got != 3 {
			t.Fatalf("retried sequence %d, want only 3", got)
		}
	})
}

func TestDiscoveryRetainsHistoryAcrossReorderedHeartbeats(t *testing.T) {
	p := wireParticipant(t)
	source, _ := listener(t)
	discovery, loc := listener(t)
	peer := GUIDPrefix{18}
	synctest.Test(t, func(t *testing.T) {
		beat := func(last SequenceNumber, count uint32) {
			heartbeat := buildHeartbeat(entitySEDPPubReader, entitySEDPPubWriter, 1, last, count, true)
			p.handle(buildMessage(peer, heartbeat), source.LocalAddr().(*net.UDPAddr))
		}
		beat(3, 2)
		beat(1, 1) // stale heartbeat, the only prompt for a retry
		p.noteSEDPReceived(peer, entitySEDPPubWriter, 1)
		// The peer's discovery address arrived after the first request.
		p.handleSPDP(peer, spdpData(peer, 90, loc))
		time.Sleep(acknackInterval)
		synctest.Wait()
	})
	if got := requestedDiscovery(t, source); !slices.Equal(got, []SequenceNumber{1, 2, 3}) {
		t.Fatalf("initial request: %v", got)
	}
	if got := requestedDiscovery(t, discovery); !slices.Equal(got, []SequenceNumber{2, 3}) {
		t.Fatalf("retry forgot earlier history: %v", got)
	}
}

func TestDiscoveryDropsStaleRetries(t *testing.T) {
	for _, action := range []string{"data", "gap", "trim", "expiry", "reuse", "close"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newParticipant(Config{})
				key := writerKey{prefix: GUIDPrefix{19}, entity: entitySEDPPubWriter}
				hb := discoveryHeartbeat(t, 1, 1)
				p.handleHeartbeat(key.prefix, hb, nil)
				p.handleHeartbeat(key.prefix, hb, nil)
				switch action {
				case "data":
					p.noteSEDPReceived(key.prefix, key.entity, 1)
				case "gap":
					p.handle(buildMessage(key.prefix, buildGap(entitySEDPPubReader, key.entity, 1, 1)), nil)
				case "trim":
					p.handleHeartbeat(key.prefix, discoveryHeartbeat(t, 2, 1), nil)
				case "expiry":
					p.mu.Lock()
					p.peerExpiry[key.prefix] = time.Now().Add(acknackInterval / 2)
					p.mu.Unlock()
				case "reuse":
					p.mu.Lock()
					p.removePeerLocked(key.prefix)
					p.mu.Unlock()
					p.handleHeartbeat(key.prefix, hb, nil)
				case "close":
					_ = p.Close()
				}
				time.Sleep(2 * acknackInterval)
				synctest.Wait()
				if got := p.ackCount[key]; got != 1 {
					t.Fatalf("stale retry after %s: %d requests", action, got)
				}
			})
		})
	}
}

func TestDiscoveryReplaysPastRejectedAnnouncement(t *testing.T) {
	malformed := buildData(entitySEDPPubReader, entitySEDPPubWriter, 1, nil)
	binary.LittleEndian.PutUint16(malformed[6:8], 100) // octetsToInlineQos past end
	for _, tc := range []struct {
		name     string
		rejected []byte
		recover  bool
	}{
		{"fragmented", buildDataFrag(entitySEDPPubReader, entitySEDPPubWriter, 1, 1, 4, 8, make([]byte, 4)), false},
		{"malformed", malformed, false},
		{"corrected on retry", malformed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := wireParticipant(t)
			receiver, loc := listener(t)
			peer := GUIDPrefix{1, 15, 67}
			p.peers[peer] = []Locator{loc}
			hb := discoveryHeartbeat(t, 1, 600)
			announce := func(sn SequenceNumber) {
				ep := Endpoint{GUID: GUID{Prefix: peer, EntityID: uint32(sn)<<8 | 0x02}, Topic: "rt/test", Type: "Image"}
				d := publicationData(ep, sn)
				p.handle(buildMessage(peer, buildData(entitySEDPPubReader, entitySEDPPubWriter, sn, d.Payload)), nil)
			}
			var requestedFirst int
			// Three windows of history and one retry of the first sequence.
			for range 4 {
				p.handleHeartbeat(peer, hb, nil)
				for _, sn := range requestedDiscovery(t, receiver) {
					if sn == 1 {
						requestedFirst++
						if !tc.recover || requestedFirst == 1 {
							// Duplicate packets in one round are not separate retries.
							p.handle(buildMessage(peer, tc.rejected, tc.rejected), nil)
							continue
						}
					}
					announce(sn)
				}
				state := p.sedpSeen[writerKey{prefix: peer, entity: entitySEDPPubWriter}]
				state.lastRequest = state.lastRequest.Add(-acknackInterval)
			}
			want := 599
			if tc.recover {
				want++
			}
			if got := len(p.Endpoints()); got != want {
				t.Fatalf("discovered %d of %d endpoints, requested SN 1 %d times", got, want, requestedFirst)
			}
			if requestedFirst != 2 {
				t.Fatalf("requested SN 1 %d times, want one retry", requestedFirst)
			}
			// Retiring a request must not suppress a late, valid announcement.
			if !tc.recover {
				announce(1)
				if got := len(p.Endpoints()); got != 600 {
					t.Fatalf("late correction left %d of 600 endpoints", got)
				}
			}
			assertDiscoverySilent(t, p, peer, hb)
		})
	}
}

func TestDiscoveryDoesNotRetireUnansweredRequests(t *testing.T) {
	p := wireParticipant(t)
	receiver, loc := listener(t)
	peer := GUIDPrefix{1, 15, 68}
	p.peers[peer] = []Locator{loc}
	hb := discoveryHeartbeat(t, 1, 1)
	otherReader := buildDataFrag(entitySEDPSubReader, entitySEDPPubWriter, 1, 1, 4, 8, make([]byte, 4))
	otherWriter := buildDataFrag(entitySEDPPubReader, entitySEDPSubWriter, 1, 1, 4, 8, make([]byte, 4))
	short := buildSubmessage(subDATA, 0, make([]byte, 16))
	for range 3 {
		p.handleHeartbeat(peer, hb, nil)
		if got := requestedDiscovery(t, receiver); !slices.Equal(got, []SequenceNumber{1}) {
			t.Fatalf("missing announcement was retired: %v", got)
		}
		p.handle(buildMessage(peer, otherReader, otherWriter, short), nil)
		state := p.sedpSeen[writerKey{prefix: peer, entity: entitySEDPPubWriter}]
		state.lastRequest = state.lastRequest.Add(-acknackInterval)
	}
}
