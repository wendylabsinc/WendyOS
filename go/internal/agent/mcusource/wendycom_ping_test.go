package mcusource

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/ros2camera"
	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// boardClock answers pings as firmware with the ping reply does: with its
// clock when the command arrived and when the answer left. Its clock started
// five seconds before it did, and each way takes a millisecond.
type boardClock struct{ boot time.Time }

func newBoardClock() boardClock { return boardClock{boot: time.Now().Add(-5 * time.Second)} }

func (b boardClock) us() uint64 { return uint64(time.Since(b.boot).Microseconds()) }

func (b boardClock) answer(context.Context) (liteclient.ClockPing, error) {
	ping := liteclient.ClockPing{Sent: time.Now()}
	time.Sleep(time.Millisecond)
	rx := b.us()
	tx := b.us()
	time.Sleep(time.Millisecond)
	// ts_us comes back zero from a board; it is not this end's send time.
	ping.Reply, ping.Received = &sensorlinkpb.Ping{RxUs: &rx, TxUs: &tx}, time.Now()
	return ping, nil
}

func answersWithoutItsClock(context.Context) (liteclient.ClockPing, error) {
	sent := time.Now()
	return liteclient.ClockPing{Sent: sent, Received: sent.Add(time.Millisecond)}, nil
}

// answering answers the pings its script says to, in order, and leaves the
// others unanswered as a slow or lossy link does. It answers every ping past
// the script's end.
func (b boardClock) answering(script ...bool) func(context.Context) (liteclient.ClockPing, error) {
	var mu sync.Mutex
	return func(ctx context.Context) (liteclient.ClockPing, error) {
		mu.Lock()
		answers := len(script) == 0 || script[0]
		if len(script) > 0 {
			script = script[1:]
		}
		mu.Unlock()
		if !answers {
			return liteclient.ClockPing{}, errors.New("timeout waiting for response to request 9")
		}
		return b.answer(ctx)
	}
}

// unansweredStreak is as many pings in a row as the transport says of that
// they went unanswered.
func unansweredStreak() []bool { return make([]bool, wendycomPingsUnanswered) }

// messages are the log lines so far, in the order they were written.
func messages(logs *observer.ObservedLogs) []string {
	var said []string
	for _, e := range logs.All() {
		said = append(said, e.Message)
	}
	return said
}

// requireSaid fails unless the log lines so far are one for each of want, in
// that order, each holding its piece of text.
func requireSaid(t *testing.T, logs *observer.ObservedLogs, want ...string) {
	t.Helper()
	said := messages(logs)
	if len(said) != len(want) {
		t.Fatalf("log lines = %q, want %d that say %q", said, len(want), want)
	}
	for i, piece := range want {
		if !strings.Contains(said[i], piece) {
			t.Fatalf("log line %d = %q, want it to say %q (all lines: %q)", i, said[i], piece, said)
		}
	}
}

const (
	saysUnanswered   = "leaves pings unanswered"
	saysAnswers      = "answers pings with readings of its clock"
	saysAnswersAgain = "answers pings again"
)

// keptBrackets is where a transport hands its brackets on.
type keptBrackets struct {
	mu       sync.Mutex
	brackets []sensorlink.ClockBracket
}

func (k *keptBrackets) take(b sensorlink.ClockBracket) {
	k.mu.Lock()
	k.brackets = append(k.brackets, b)
	k.mu.Unlock()
}

func (k *keptBrackets) all() []sensorlink.ClockBracket {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]sensorlink.ClockBracket(nil), k.brackets...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// pingedStream opens a stream on a transport that hands its brackets on.
func pingedStream(t *testing.T, c *fakeWendycomClient) (frames <-chan *sensorlink.SensorFrame, closeStream func() error, brackets *keptBrackets, logs *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zap.DebugLevel)
	tr, _ := newTestWendycomTransport(zap.New(core), c)
	t.Cleanup(func() { tr.Close() })
	var _ clockTransport = tr
	brackets = &keptBrackets{}
	tr.setClockBrackets(brackets.take)
	frames, closeStream, err := tr.Stream(context.Background(), []uint32{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeStream() }) //nolint:errcheck
	return frames, closeStream, brackets, logs
}

func requireFrame(t *testing.T, frames <-chan *sensorlink.SensorFrame, seq uint32) {
	t.Helper()
	select {
	case f, ok := <-frames:
		if !ok || f.Seq != seq {
			t.Fatalf("got frame %v (stream open: %v), want frame %d", f, ok, seq)
		}
	case <-time.After(time.Second):
		t.Fatalf("frame %d was not delivered", seq)
	}
}

func TestWendycomTransportHandsOnABracketForEachPingTheBoardAnswered(t *testing.T) {
	c := newFakeWendycomClient()
	board := newBoardClock()
	c.ping = board.answer
	_, _, kept, logs := pingedStream(t, c)

	waitFor(t, "the board has answered three pings", func() bool { return len(kept.all()) >= 3 })
	for _, b := range kept.all() {
		// This end's own send and receive times bracket the board's readings,
		// give or take the microsecond the board reads in.
		sent, received := b.Sent.Sub(board.boot), b.Received.Sub(board.boot)
		if !b.Received.After(b.Sent) || b.PeerRx < sent-time.Microsecond || b.PeerTx < b.PeerRx || b.PeerTx > received+time.Microsecond {
			t.Fatalf("the board had the ping from %s to %s; this end sent it at %s and had the answer at %s", b.PeerRx, b.PeerTx, sent, received)
		}
	}
	// One line for all of them, with how long the first took there and back.
	requireSaid(t, logs, saysAnswers)
	if roundTrip, _ := logs.All()[0].ContextMap()["round_trip"].(time.Duration); roundTrip < 2*time.Millisecond || roundTrip > time.Second {
		t.Fatalf("the line gives the ping's round trip as %v (%v), want the two milliseconds it took or a little more", roundTrip, logs.All()[0].ContextMap())
	}
}

// A line that says a board gives no clock says which board: the name it was
// paired under and the identity it was paired by.
func TestWendycomTransportNamesTheBoardThatRefusesItsPing(t *testing.T) {
	for name, tc := range map[string]struct {
		pairing SensorPairing
		source  string
	}{
		"paired by principal": {SensorPairing{Name: "bench camera", SourcePrincipalURI: meshSourcePrincipal, Transport: "wendycom"}, meshSourcePrincipal},
		"paired by asset ID":  {SensorPairing{Name: "bench camera", SourceAssetID: 7, Transport: "wendycom"}, "asset:7"},
	} {
		t.Run(name, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			made, err := NewWendyComTransport(zap.New(core), "cert", "chain", "key", tc.pairing, "board:4884", "")
			if err != nil {
				t.Fatal(err)
			}
			tr := made.(*wendycomTransport)
			t.Cleanup(func() { tr.Close() })
			c := newFakeWendycomClient()
			if tc.pairing.SourcePrincipalURI != "" {
				c.peerCert = certWithURI(tc.pairing.SourcePrincipalURI)
			}
			tr.connect = func(context.Context) (wendycomClient, error) { return c, nil }
			tr.setClockBrackets(func(sensorlink.ClockBracket) {})
			_, closeStream, err := tr.Stream(context.Background(), []uint32{1})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { closeStream() }) //nolint:errcheck

			refused := func() []observer.LoggedEntry {
				return logs.FilterMessageSnippet("refuses a ping from this device").All()
			}
			waitFor(t, "the transport has said the board refuses its ping", func() bool { return len(refused()) > 0 })
			if fields := refused()[0].ContextMap(); fields["name"] != "bench camera" || fields["source"] != tc.source || fields["addr"] != "board:4884" {
				t.Fatalf("the line names its board as %v, want bench camera, %s at board:4884", fields, tc.source)
			}
		})
	}
}

// Firmware from before the ping reply, and firmware that answers a ping with
// nothing in it: no bracket, one log line, no more pings, and the frames go on.
func TestWendycomTransportStopsPingingABoardThatGivesNoClock(t *testing.T) {
	for name, tc := range map[string]struct {
		ping  func(context.Context) (liteclient.ClockPing, error)
		pings int
		says  string
	}{
		"refuses a device peer's ping": {nil, 1, "refuses a ping from this device"},
		"answers without its clock":    {answersWithoutItsClock, 1, "answers a ping without its clock's readings"},
		"answers half of its clock": {func(context.Context) (liteclient.ClockPing, error) {
			rx, sent := uint64(7), time.Now()
			return liteclient.ClockPing{Sent: sent, Received: sent.Add(time.Millisecond), Reply: &sensorlinkpb.Ping{RxUs: &rx}}, nil
		}, 1, "answers a ping without its clock's readings"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newFakeWendycomClient()
			c.ping = tc.ping
			frames, _, kept, logs := pingedStream(t, c)

			waitFor(t, "the transport has said it stops pinging", func() bool { return logs.Len() > 0 })
			// Long enough for several more pings of the opening burst.
			time.Sleep(350 * time.Millisecond)
			if got := c.pingCount(); got != tc.pings {
				t.Errorf("%d pings sent, want pinging to stop after %d", got, tc.pings)
			}
			if entries := logs.FilterMessageSnippet(tc.says).All(); len(entries) != 1 || logs.Len() != 1 {
				t.Errorf("log lines = %v, want one that %q", logs.All(), tc.says)
			}
			if got := kept.all(); len(got) != 0 {
				t.Errorf("brackets handed on: %v", got)
			}
			c.send(wholeFrame(1, 41))
			requireFrame(t, frames, 41)
			select {
			case <-c.Done():
				t.Error("the connection was closed")
			default:
			}
		})
	}
}

// Silence says the link is slow or lossy now, not that the firmware is old:
// the board keeps being pinged, one log line says so, and the frames go on.
func TestWendycomTransportKeepsPingingABoardThatLeavesPingsUnanswered(t *testing.T) {
	c := newFakeWendycomClient()
	c.ping = newBoardClock().answering(make([]bool, 64)...)
	frames, _, kept, logs := pingedStream(t, c)

	waitFor(t, "more pings are sent than the transport says went unanswered", func() bool {
		return c.pingCount() >= wendycomPingsUnanswered+3
	})
	requireSaid(t, logs, saysUnanswered)
	if fields := logs.All()[0].ContextMap(); fields["pings"] != int64(wendycomPingsUnanswered) || fields["error"] == nil {
		t.Errorf("the line's fields are %v, want the %d pings and the last one's error", fields, wendycomPingsUnanswered)
	}
	if got := kept.all(); len(got) != 0 {
		t.Errorf("brackets handed on: %v", got)
	}
	c.send(wholeFrame(1, 41))
	requireFrame(t, frames, 41)
	select {
	case <-c.Done():
		t.Error("the connection was closed")
	default:
	}
}

// A board that answers after a silence has its brackets handed on again. A
// ping or two lost between answers is not worth a line. The script is as long
// as the opening burst of pings.
func TestWendycomTransportHandsOnBracketsOnceASilentBoardAnswers(t *testing.T) {
	c := newFakeWendycomClient()
	script := append(unansweredStreak(), false, true, false, true, true)
	c.ping = newBoardClock().answering(script...)
	_, _, kept, logs := pingedStream(t, c)

	waitFor(t, "the board has answered three pings", func() bool { return len(kept.all()) >= 3 })
	if got := c.pingCount(); got < len(script) {
		t.Errorf("%d pings sent, want the %d it took", got, len(script))
	}
	requireSaid(t, logs, saysUnanswered, saysAnswers)
	if roundTrip, _ := logs.All()[1].ContextMap()["round_trip"].(time.Duration); roundTrip < 2*time.Millisecond {
		t.Errorf("the line gives the ping's round trip as %v, want the two milliseconds it took or a little more", roundTrip)
	}
}

// What the board's clock rests on is said when it changes, not once a ping:
// at the first answer, once for each run of unanswered pings, and when
// answers resume. The script is as long as the opening burst of pings.
func TestWendycomTransportSaysOnceWhenPingsStopAndStartBeingAnswered(t *testing.T) {
	c := newFakeWendycomClient()
	script := append([]bool{true}, unansweredStreak()...)
	script = append(append(script, true), unansweredStreak()...)
	c.ping = newBoardClock().answering(script...)
	_, _, kept, logs := pingedStream(t, c)

	waitFor(t, "the board has left its pings unanswered a second time", func() bool { return logs.Len() >= 4 })
	requireSaid(t, logs, saysAnswers, saysUnanswered, saysAnswersAgain, saysUnanswered)
	for _, i := range []int{0, 2} {
		if roundTrip, _ := logs.All()[i].ContextMap()["round_trip"].(time.Duration); roundTrip < 2*time.Millisecond {
			t.Errorf("log line %d gives the ping's round trip as %v, want the two milliseconds it took or a little more", i, roundTrip)
		}
	}
	if got := len(kept.all()); got != 2 {
		t.Errorf("%d brackets handed on, want one for each of the two pings answered", got)
	}
}

// A ping the board has not answered holds no frame back, and pinging ends with
// the stream.
func TestWendycomTransportPingsBesideTheFrames(t *testing.T) {
	c := newFakeWendycomClient()
	pinging := make(chan struct{}, 8)
	ended := make(chan struct{}, 8)
	c.ping = func(ctx context.Context) (liteclient.ClockPing, error) {
		pinging <- struct{}{}
		<-ctx.Done()
		ended <- struct{}{}
		return liteclient.ClockPing{}, ctx.Err()
	}
	frames, closeStream, kept, logs := pingedStream(t, c)
	<-pinging
	for seq := uint32(0); seq < 5; seq++ {
		c.send(wholeFrame(1, seq))
		requireFrame(t, frames, seq)
	}
	if err := closeStream(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("the ping in flight was not given up when the stream closed")
	}
	time.Sleep(250 * time.Millisecond)
	if got := c.pingCount(); got != 1 || len(kept.all()) != 0 || logs.FilterMessageSnippet("ping").Len() != 0 {
		t.Fatalf("after the stream closed: %d pings, brackets %v, logs %v", got, kept.all(), logs.All())
	}
}

func TestWendycomTransportStopsPingingWhenTheBoardDropsOff(t *testing.T) {
	c := newFakeWendycomClient()
	c.ping = newBoardClock().answer
	frames, _, kept, _ := pingedStream(t, c)
	waitFor(t, "the board has answered a ping", func() bool { return len(kept.all()) > 0 })
	c.dropOff()
	requireClosed(t, frames)
	time.Sleep(50 * time.Millisecond)
	pings := c.pingCount()
	time.Sleep(250 * time.Millisecond)
	if got := c.pingCount(); got != pings {
		t.Fatalf("%d more pings after the board dropped off", got-pings)
	}
}

// Without anything that places frames by pings the board is not pinged.
func TestWendycomTransportDoesNotPingUnasked(t *testing.T) {
	c := newFakeWendycomClient()
	c.ping = newBoardClock().answer
	tr, _ := newTestWendycomTransport(zap.NewNop(), c)
	defer tr.Close()
	_, closeStream, err := tr.Stream(context.Background(), []uint32{1})
	if err != nil {
		t.Fatal(err)
	}
	defer closeStream() //nolint:errcheck
	time.Sleep(150 * time.Millisecond)
	if got := c.pingCount(); got != 0 {
		t.Fatalf("%d pings sent with nobody to take the answers", got)
	}
}

// Through the supervisor, the pings a Wendy Lite board answers reach what
// places its camera frames and what places its sensor readings.
func TestSupervisorPlacesAWendycomBoardsFramesByItsPings(t *testing.T) {
	c := newFakeWendycomClient()
	board := newBoardClock()
	c.ping = board.answer
	c.manifest = &sensorlinkpb.SensorManifest{Sensors: append(genericDescriptors(1),
		&sensorlinkpb.SensorDescriptor{ChannelId: 3, InputId: 1, Name: "cam",
			Format: &sensorlinkpb.SensorDescriptor_Video{Video: &sensorlinkpb.VideoFormat{Codec: sensorlinkpb.VideoFormat_MJPEG, Width: 320, Height: 240, Fps: 10}}})}
	tr, _ := newTestWendycomTransport(zap.NewNop(), c)

	node := &keptFrames{}
	camera := &fixedFrameClock{}
	sensors := &clockedSink{pickySink: pickySink{accept: map[uint32]bool{1: true}}}
	s := NewSupervisor(zap.NewNop(), node, func(SensorPairing, string) (SensorTransport, error) { return tr, nil },
		func(string) ros2camera.CameraWriter { return node }, nil)
	s.SetFrameClocks(func(time.Time) FrameClock { return camera })
	s.SetGenericSink(sensors)

	streamed := make(chan error, 1)
	go func() {
		_, err := s.streamOnce(context.Background(), SensorPairing{SourceAssetID: 7, Transport: "wendycom"}, "board")
		streamed <- err
	}()
	bracketsOf := func(mu *sync.Mutex, brackets *[]sensorlink.ClockBracket) []sensorlink.ClockBracket {
		mu.Lock()
		defer mu.Unlock()
		return append([]sensorlink.ClockBracket(nil), *brackets...)
	}
	waitFor(t, "the camera's clock and the sensor sink have a bracket each", func() bool {
		return len(bracketsOf(&camera.mu, &camera.brackets)) > 0 && len(bracketsOf(&sensors.mu, &sensors.brackets)) > 0
	})
	for name, got := range map[string][]sensorlink.ClockBracket{
		"the camera's clock": bracketsOf(&camera.mu, &camera.brackets), "the sensor sink": bracketsOf(&sensors.mu, &sensors.brackets)} {
		b := got[0]
		sent, received := b.Sent.Sub(board.boot), b.Received.Sub(board.boot)
		if b.PeerRx < sent-time.Microsecond || b.PeerTx < b.PeerRx || b.PeerTx > received+time.Microsecond {
			t.Errorf("%s: the board had the ping from %s to %s; this end sent it at %s and had the answer at %s", name, b.PeerRx, b.PeerTx, sent, received)
		}
	}
	// A camera frame the board stamped goes through that clock on its way to
	// the camera's node.
	frame := wholeFrame(3, 12)
	frame.TsUs, frame.Payload = board.us(), []byte("jpeg")
	c.send(frame)
	waitFor(t, "the frame is written to the camera's node", func() bool {
		camera.mu.Lock()
		defer camera.mu.Unlock()
		return len(camera.periods) > 0
	})
	c.dropOff()
	select {
	case err := <-streamed:
		if err != nil {
			t.Fatal(err)
		}
		if len(node.frames) != 1 || !node.frames[0].SourceTimed || node.frames[0].Sequence != 12 {
			t.Fatalf("frames written to the camera's node: %+v, want the board's frame 12, timed by its source", node.frames)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the stream did not end when the board dropped off")
	}
}
