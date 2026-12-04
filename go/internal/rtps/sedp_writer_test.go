package rtps

import (
	"net"
	"slices"
	"testing"
	"time"
)

const cameraType = "sensor_msgs::msg::dds_::CompressedImage_"

// lateReader models the reader a peer has for our subscription announcements,
// as CycloneDDS and Fast DDS run it: reliable and in order. It expects
// sequence number 1 first, and an announcement that arrives early is held
// until every number before it has arrived or a HEARTBEAT has put it out of
// reach. It takes no GAP, see Unsubscribe.
type lateReader struct {
	window rxWindow
	held   map[SequenceNumber]*DataSubmessage
	// taken is what the reader has acted on, in order.
	taken []*DataSubmessage
	// last is the newest sequence number the writer has said it used.
	last SequenceNumber
	// count numbers the reader's requests. A writer ignores one that is not
	// numbered higher than the last it answered.
	count uint32
}

// receive takes in what one of our participants sent to the peer.
func (r *lateReader) receive(t *testing.T, subs []received) {
	t.Helper()
	if r.held == nil {
		r.held = map[SequenceNumber]*DataSubmessage{}
	}
	for _, s := range subs {
		switch s.sub.Kind {
		case subDATA:
			if s.data.WriterID == entitySEDPSubWriter && s.data.WriterSN >= r.window.next() {
				r.held[s.data.WriterSN] = s.data
				r.window.mark(s.data.WriterSN)
			}
		case subHEARTBEAT:
			hb, err := ParseHeartbeat(s.sub)
			if err != nil {
				t.Fatal(err)
			}
			if hb.WriterID == entitySEDPSubWriter {
				r.window.advanceTo(hb.FirstSN)
				r.last = max(r.last, hb.LastSN)
			}
		}
		for sn := SequenceNumber(1); sn <= r.window.done; sn++ {
			if d := r.held[sn]; d != nil {
				r.taken = append(r.taken, d)
				delete(r.held, sn)
			}
		}
	}
}

// missing is what the reader would ask for in its next ACKNACK.
func (r *lateReader) missing() []SequenceNumber { return r.window.missing(r.last) }

// catchUp asks p for what the reader is missing, as a reliable reader does:
// where the writer stands while it has heard no heartbeat, then for each
// number it lacks, until it lacks none or p stops answering. peer is the
// reader's participant and conn where its discovery traffic arrives.
func (r *lateReader) catchUp(t *testing.T, p *Participant, peer GUIDPrefix, conn *net.UDPConn) {
	t.Helper()
	for range 8 {
		if r.last != 0 && len(r.missing()) == 0 {
			return
		}
		r.count++
		p.handle(ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, r.window.next(), r.missing(), r.count), nil)
		r.receive(t, readSubmessages(t, conn))
	}
}

// readersOf lists the readers the peer believes we have on topic: announced
// and not withdrawn since. Announcing a reader again changes nothing.
func (r *lateReader) readersOf(t *testing.T, topic string) []GUID {
	t.Helper()
	var out []GUID
	for _, d := range r.taken {
		disposed, guid := discoveryDisposal(d)
		if !disposed {
			f := parsePublication(t, d)
			if f.topic != topic || slices.Contains(out, f.endpoint) {
				continue
			}
			out = append(out, f.endpoint)
			continue
		}
		if i := slices.Index(out, guid); i >= 0 {
			out = slices.Delete(out, i, i+1)
		}
	}
	return out
}

func cameraWriter(prefix GUIDPrefix) Endpoint {
	return Endpoint{GUID: GUID{Prefix: prefix, EntityID: 0x00001403}, Topic: "rt/camera", Type: cameraType}
}

// viewOnce subscribes to a camera and withdraws the subscription, as one view
// of it does.
func viewOnce(t *testing.T, p *Participant, camera Endpoint) {
	t.Helper()
	if err := p.Subscribe(camera); err != nil {
		t.Fatal(err)
	}
	p.Unsubscribe(camera.GUID)
}

func TestSubscriptionReachesAParticipantThatMissedEarlierAnnouncements(t *testing.T) {
	p := wireParticipant(t)
	app, appLoc := listener(t)
	first := GUIDPrefix{1, 16, 1}
	addPeer(t, p, first, app, appLoc)
	viewOnce(t, p, cameraWriter(first))
	readSubmessages(t, app)

	// The app restarts while this participant keeps running. It is a new
	// participant with a new writer, and it has seen none of the above.
	restartedApp, restartedLoc := listener(t)
	restarted := GUIDPrefix{1, 16, 2}
	addPeer(t, p, restarted, restartedApp, restartedLoc)
	readSubmessages(t, restartedApp)
	if err := p.Subscribe(cameraWriter(restarted)); err != nil {
		t.Fatal(err)
	}

	var reader lateReader
	reader.receive(t, readSubmessages(t, restartedApp))
	reader.catchUp(t, p, restarted, restartedApp)
	if got := reader.readersOf(t, "rt/camera"); len(got) != 1 || got[0].Prefix != p.prefix {
		t.Fatalf("restarted app knows of readers %v on the camera topic, want ours: it holds %d announcements back and misses %v",
			got, len(reader.held), reader.missing())
	}
}

func TestSubscriptionHeartbeatIsFinalAndForEveryReader(t *testing.T) {
	p := wireParticipant(t)
	app, appLoc := listener(t)
	peer := GUIDPrefix{1, 16, 1}
	addPeer(t, p, peer, app, appLoc)
	readSubmessages(t, app)

	if err := p.Subscribe(cameraWriter(peer)); err != nil {
		t.Fatal(err)
	}
	subs := readSubmessages(t, app)
	if got := ofKind(subs, subDATA, entitySEDPSubWriter); len(got) != 1 || got[0].data.WriterSN != 1 {
		t.Fatalf("subscribing sent %d announcements, want one numbered 1", len(got))
	}
	if hb := lastHeartbeat(t, subs, entitySEDPSubWriter); hb.FirstSN != 1 || hb.LastSN != 1 {
		t.Fatalf("heartbeat covers %d..%d, want 1..1", hb.FirstSN, hb.LastSN)
	}

	p.Unsubscribe(cameraWriter(peer).GUID)
	subs = readSubmessages(t, app)
	withdrawals := ofKind(subs, subDATA, entitySEDPSubWriter)
	if len(withdrawals) != 1 || withdrawals[0].data.WriterSN != 2 {
		t.Fatalf("unsubscribing sent %d announcements, want one numbered 2", len(withdrawals))
	}
	if disposed, guid := discoveryDisposal(withdrawals[0].data); !disposed || guid.Prefix != p.prefix {
		t.Fatalf("unsubscribing sent disposed=%v for %s, want our reader withdrawn", disposed, guid)
	}
	// The announcement that is no longer in force is not offered again; the
	// withdrawal is, for a reader that lost it.
	if hb := lastHeartbeat(t, subs, entitySEDPSubWriter); hb.FirstSN != 2 || hb.LastSN != 2 {
		t.Fatalf("heartbeat covers %d..%d, want 2..2", hb.FirstSN, hb.LastSN)
	}
}

func TestSubscriptionAcknackIsAnsweredWithWhatTheReaderLacks(t *testing.T) {
	p := wireParticipant(t)
	app, appLoc := listener(t)
	peer := GUIDPrefix{1, 16, 1}
	addPeer(t, p, peer, app, appLoc)
	other := Endpoint{GUID: GUID{Prefix: peer, EntityID: 0x00001503}, Topic: "rt/depth", Type: cameraType}
	viewOnce(t, p, cameraWriter(peer))         // announcements 1 and 2
	if err := p.Subscribe(other); err != nil { // announcement 3
		t.Fatal(err)
	}
	// Announcements 4 and 5, then 6: the depth reader again, see Unsubscribe.
	viewOnce(t, p, cameraWriter(peer))
	readSubmessages(t, app)

	// A reader that has nothing yet asks where the writer stands, as
	// CycloneDDS does once a second until it has heard a heartbeat.
	p.handle(ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 1, nil, 0), nil)
	subs := readSubmessages(t, app)
	if len(subs) == 0 || subs[0].sub.Kind != subINFO_DST || string(subs[0].sub.Body) != string(peer[:]) {
		t.Fatalf("answer is not addressed to the reader's participant: kinds %#x", kinds(subs))
	}
	if got := ofKind(subs, subDATA, entitySEDPSubWriter); len(got) != 0 {
		t.Fatalf("resent %d announcements nobody asked for", len(got))
	}
	if hb := lastHeartbeat(t, subs, entitySEDPSubWriter); hb.FirstSN != 5 || hb.LastSN != 6 {
		t.Fatalf("heartbeat covers %d..%d, want 5..6", hb.FirstSN, hb.LastSN)
	}

	// It then asks for everything, numbering its requests from zero as Fast
	// DDS does.
	p.handle(ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 0, []SequenceNumber{1, 2, 3, 4, 5, 6}, 1), nil)
	subs = readSubmessages(t, app)
	inForce := map[SequenceNumber]string{}
	withdrawn := map[SequenceNumber]bool{}
	for _, r := range ofKind(subs, subDATA, entitySEDPSubWriter) {
		if disposed, _ := discoveryDisposal(r.data); disposed {
			withdrawn[r.data.WriterSN] = true
		} else {
			inForce[r.data.WriterSN] = parsePublication(t, r.data).topic
		}
	}
	if len(inForce) != 1 || inForce[6] != "rt/depth" {
		t.Fatalf("resent announcements %v, want only 6", inForce)
	}
	// A writer that lost a withdrawal would keep sending frames to a reader
	// that is gone.
	if len(withdrawn) != 1 || !withdrawn[5] {
		t.Fatalf("resent withdrawals %v, want 5", withdrawn)
	}
	if hb := lastHeartbeat(t, subs, entitySEDPSubWriter); hb.FirstSN != 5 || hb.LastSN != 6 {
		t.Fatalf("heartbeat covers %d..%d, want 5..6", hb.FirstSN, hb.LastSN)
	}
}

// What a peer can ask for has to be one run of sequence numbers, each of
// which can be resent, however subscriptions come and go.
func TestSubscriptionAnnouncementsOnOfferAreOneRunWithNoneWrittenOff(t *testing.T) {
	p := wireParticipant(t)
	app, appLoc := listener(t)
	peer := GUIDPrefix{1, 16, 1}
	addPeer(t, p, peer, app, appLoc)
	readSubmessages(t, app)
	topics := []string{"rt/front", "rt/rear", "rt/left", "rt/right"}
	writer := func(i int) Endpoint {
		return Endpoint{GUID: GUID{Prefix: peer, EntityID: uint32(0x1003 + i<<8)}, Topic: topics[i], Type: cameraType}
	}
	inForce := map[int]bool{}
	// Cameras are viewed and left in no particular order, some of them while
	// others are still being viewed.
	for step, i := range []int{0, 1, 2, 1, 3, 0, 1, 2, 3, 1, 0, 0} {
		if inForce[i] {
			p.Unsubscribe(writer(i).GUID)
		} else if err := p.Subscribe(writer(i)); err != nil {
			t.Fatal(err)
		}
		inForce[i] = !inForce[i]

		subs := readSubmessages(t, app)
		if got := gaps(t, subs); len(got) != 0 {
			t.Fatalf("step %d wrote off %v", step, got)
		}
		hb := lastHeartbeat(t, subs, entitySEDPSubWriter)
		p.mu.Lock()
		for sn := hb.FirstSN; sn <= hb.LastSN; sn++ {
			if p.subHistory[sn] == nil {
				t.Errorf("step %d: heartbeat offers %d..%d, and %d cannot be resent", step, hb.FirstSN, hb.LastSN, sn)
			}
		}
		kept := len(p.subHistory)
		p.mu.Unlock()
		if want := int(hb.LastSN - hb.FirstSN + 1); kept != want {
			t.Fatalf("step %d: %d announcements kept for the %d on offer", step, kept, want)
		}

		// A participant that has seen none of this ends up knowing exactly
		// the readers in force.
		late := lateReader{count: uint32(step) * 100}
		late.catchUp(t, p, peer, app)
		if left := late.missing(); len(left) != 0 {
			t.Fatalf("step %d: a late reader is left without %v", step, left)
		}
		for i, topic := range topics {
			want := 0
			if inForce[i] {
				want = 1
			}
			if got := len(late.readersOf(t, topic)); got != want {
				t.Fatalf("step %d: a late reader knows of %d readers on %s, want %d", step, got, topic, want)
			}
		}
	}
}

// A peer that has followed along from the start must not lose a reader that
// is still in force when another one is withdrawn.
func TestWithdrawingOneSubscriptionLeavesTheOthersInForce(t *testing.T) {
	p := wireParticipant(t)
	app, appLoc := listener(t)
	peer := GUIDPrefix{1, 16, 1}
	addPeer(t, p, peer, app, appLoc)
	readSubmessages(t, app)
	depth := Endpoint{GUID: GUID{Prefix: peer, EntityID: 0x00001503}, Topic: "rt/depth", Type: cameraType}

	var reader lateReader
	if err := p.Subscribe(depth); err != nil {
		t.Fatal(err)
	}
	reader.receive(t, readSubmessages(t, app))
	before := reader.readersOf(t, "rt/depth")
	viewOnce(t, p, cameraWriter(peer))
	reader.receive(t, readSubmessages(t, app))

	if left := reader.missing(); len(left) != 0 {
		t.Fatalf("a reader that lost nothing has to ask for %v", left)
	}
	if got := reader.readersOf(t, "rt/depth"); len(before) != 1 || !slices.Equal(got, before) {
		t.Fatalf("depth readers were %v and are %v, want the same one", before, got)
	}
	if got := reader.readersOf(t, "rt/camera"); len(got) != 0 {
		t.Fatalf("the withdrawn camera reader is still known: %v", got)
	}
}

func TestSubscriptionAcknackThatNeedsNoAnswerGetsNone(t *testing.T) {
	p := wireParticipant(t)
	app, appLoc := listener(t)
	peer := GUIDPrefix{1, 16, 1}
	addPeer(t, p, peer, app, appLoc)
	readSubmessages(t, app)
	answered := func(what string, msg []byte, want bool) {
		t.Helper()
		p.handle(msg, nil)
		if got := len(readSubmessages(t, app)) != 0; got != want {
			t.Fatalf("%s: answered = %v, want %v", what, got, want)
		}
	}
	answered("nothing announced yet", ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 1, nil, 0), false)
	if err := p.Subscribe(cameraWriter(peer)); err != nil {
		t.Fatal(err)
	}
	readSubmessages(t, app)
	elsewhere := GUIDPrefix{1, 15, 200}
	answered("addressed to another participant", ackMessage(peer, &elsewhere, entitySEDPSubReader, entitySEDPSubWriter, 1, []SequenceNumber{1}, 1), false)
	answered("from a participant that never announced itself", ackMessage(GUIDPrefix{1, 15, 201}, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 1, []SequenceNumber{1}, 1), false)
	answered("from a reader that is not the subscriptions reader", ackMessage(peer, &p.prefix, entitySEDPPubReader, entitySEDPSubWriter, 1, []SequenceNumber{1}, 1), false)
	answered("first request", ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 1, []SequenceNumber{1}, 5), true)
	answered("same request again", ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 1, []SequenceNumber{1}, 5), false)
	answered("reader that has everything", ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 2, nil, 6), false)
}

func TestSubscriptionAcknackFloodIsAnsweredAtABoundedRate(t *testing.T) {
	p := wireParticipant(t)
	app, appLoc := listener(t)
	peer := GUIDPrefix{1, 16, 1}
	addPeer(t, p, peer, app, appLoc)
	if err := p.Subscribe(cameraWriter(peer)); err != nil {
		t.Fatal(err)
	}
	readSubmessages(t, app)
	for count := uint32(1); count <= 500; count++ {
		p.handle(ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 1, []SequenceNumber{1}, count), nil)
	}
	if got := len(ofKind(readSubmessages(t, app), subHEARTBEAT, entitySEDPSubWriter)); got == 0 || got > maxAcknackAnswersPerSecond {
		t.Fatalf("500 requests in a burst were answered %d times, want between 1 and %d", got, maxAcknackAnswersPerSecond)
	}
}

func TestAnnounceTickRepeatsSubscriptionsAndWhereTheyStand(t *testing.T) {
	p := wireParticipant(t)
	app, appLoc := listener(t)
	peer := GUIDPrefix{1, 16, 1}
	addPeer(t, p, peer, app, appLoc)
	viewOnce(t, p, cameraWriter(peer))
	if err := p.Subscribe(cameraWriter(peer)); err != nil {
		t.Fatal(err)
	}
	readSubmessages(t, app)

	// A reader that lost both the announcement and its heartbeat catches up
	// on the next tick instead of never.
	p.announce()
	var reader lateReader
	reader.receive(t, readSubmessages(t, app))
	reader.catchUp(t, p, peer, app)
	if got := reader.readersOf(t, "rt/camera"); len(got) != 1 {
		t.Fatalf("after the tick the peer knows of %d readers on the camera topic, want 1 (missing %v)", len(got), reader.missing())
	}
}

func TestParticipantThatNeverSubscribedSendsNoSubscriptionHeartbeat(t *testing.T) {
	p := wireParticipant(t)
	app, appLoc := listener(t)
	addPeer(t, p, GUIDPrefix{1, 16, 1}, app, appLoc)
	readSubmessages(t, app)
	p.announce()
	if got := ofKind(readSubmessages(t, app), subHEARTBEAT, entitySEDPSubWriter); len(got) != 0 {
		t.Fatalf("%d heartbeats for a subscriptions writer that has announced nothing", len(got))
	}
}

func TestViewsLeaveNothingBehindToResendButTheLastWithdrawal(t *testing.T) {
	p := wireParticipant(t)
	peer := GUIDPrefix{1, 16, 1}
	for range 200 {
		viewOnce(t, p, cameraWriter(peer))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if got := len(p.subHistory); got != 1 {
		t.Fatalf("%d announcements kept after 200 views, want the last withdrawal alone", got)
	}
}

func TestDepartedPeerRequestStateIsForgottenByAReadOnlyParticipant(t *testing.T) {
	p := wireParticipant(t)
	app, appLoc := listener(t)
	peer := GUIDPrefix{1, 16, 1}
	addPeer(t, p, peer, app, appLoc)
	if err := p.Subscribe(cameraWriter(peer)); err != nil {
		t.Fatal(err)
	}
	p.handle(ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 1, []SequenceNumber{1}, 1), nil)
	p.mu.Lock()
	kept := len(p.acks)
	p.expirePeersLocked(time.Now().Add(time.Hour))
	left := len(p.acks)
	p.mu.Unlock()
	if kept != 1 || left != 0 {
		t.Fatalf("request state for %d readers while the peer was there and %d after it left, want 1 and 0", kept, left)
	}
}

func TestPublishingParticipantAnswersSubscriptionAcknacksToo(t *testing.T) {
	p := publishingParticipant(t)
	app, appLoc := listener(t)
	peer := GUIDPrefix{1, 16, 1}
	addPeer(t, p, peer, app, appLoc, udpv4Locator(net.IPv4(127, 0, 0, 1), 7411))
	viewOnce(t, p, cameraWriter(peer))
	readSubmessages(t, app)
	p.handle(ackMessage(peer, &p.prefix, entitySEDPSubReader, entitySEDPSubWriter, 1, nil, 0), nil)
	if hb := lastHeartbeat(t, readSubmessages(t, app), entitySEDPSubWriter); hb.FirstSN != 2 || hb.LastSN != 2 {
		t.Fatalf("heartbeat covers %d..%d, want 2..2", hb.FirstSN, hb.LastSN)
	}
}
