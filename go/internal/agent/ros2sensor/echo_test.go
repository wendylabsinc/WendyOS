package ros2sensor

import (
	"strconv"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/mcusource"
	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
)

func us(n int) time.Duration { return time.Duration(n) * time.Microsecond }

// fakeBoard is a board whose clock started at boot on this device's clock and
// gains fastPPM parts per million on it. It reads whole microseconds, as
// esp_timer does.
type fakeBoard struct {
	boot    time.Duration
	fastPPM int64
}

func (b fakeBoard) at(device time.Duration) time.Duration {
	d := device - b.boot
	return (d + d*time.Duration(b.fastPPM)/1_000_000).Truncate(time.Microsecond)
}

// exchange is one echo: the request takes out to reach the board, the board
// holds it for held, and the reply takes back.
func (b fakeBoard) exchange(sent, out, held, back time.Duration) bracket {
	return bracket{sent: sent, received: sent + out + held + back, boardRx: b.at(sent + out), boardTx: b.at(sent + out + held)}
}

func abs(d time.Duration) time.Duration { return max(d, -d) }

// A board 40 ppm fast behind a link that is slower towards the board (3 ms)
// than back (1 ms), whose frames take 2 ms at best.
func TestTwoWayMappingRemovesTheTransitTheOneWayEstimateCannotSee(t *testing.T) {
	board := fakeBoard{boot: boardOffset, fastPPM: 40}
	echo := newEchoClock(time.Time{})
	oneWay, twoWay := sourceClock{}, sourceClock{twoWay: echo}
	const period = 20 * time.Millisecond
	for i := 0; i < 3000; i++ {
		now := 100*time.Second + time.Duration(i)*period
		if i%100 == 0 {
			k := i / 100
			echo.add(board.exchange(now-ms(1), ms(3)+us(200*(k%3)), us(150), ms(1)+us(100*(k%4))))
		}
		transit := ms(2) + us(300*(i%7))
		late, _ := oneWay.place(board.at(now), 0, now+transit, period)
		taken, uncertainty := twoWay.place(board.at(now), 0, now+transit, period)
		if i < 500 {
			continue
		}
		if !twoWay.viaEcho || oneWay.viaEcho {
			t.Fatalf("frame %d: placed by echo: with brackets %v, without %v", i, twoWay.viaEcho, oneWay.viaEcho)
		}
		// Within its bound, and the bound is half a round trip plus drift.
		if abs(taken-now) > uncertainty || uncertainty > ms(3) {
			t.Fatalf("frame %d: two-way placement is %s off with a bound of %s", i, taken-now, uncertainty)
		}
		// The one-way estimate is late by the fastest transit, 2 ms.
		if off := late - now; abs(off-ms(2)) > us(50) {
			t.Fatalf("frame %d: one-way placement is %s late, want the fastest transit, 2ms", i, off)
		}
		if abs(taken-now) >= late-now {
			t.Fatalf("frame %d: two-way is %s off, one-way %s", i, taken-now, late-now)
		}
	}
	if twoWay.segment != 1 {
		t.Fatalf("a steady board started mapping segment %d", twoWay.segment)
	}
}

func TestSamplesKeepTheirOrderAndSpacingWhenTheTwoWayMappingArrives(t *testing.T) {
	board := fakeBoard{boot: boardOffset}
	echo := newEchoClock(time.Time{})
	c := sourceClock{twoWay: echo}
	const period = 10 * time.Millisecond
	var last time.Duration
	for i := 0; i < 400; i++ {
		now := 100*time.Second + time.Duration(i)*period
		if i == 200 {
			// The first reply: the offset in use is 4 ms late until now.
			echo.add(board.exchange(now-ms(1), us(400), us(100), us(400)))
		}
		taken, uncertainty := c.place(board.at(now), 0, now+ms(4), period)
		if i > 0 && (taken <= last || taken-last > period || taken-last < period/2) {
			t.Fatalf("frame %d is placed %s after the one before; the board took them %s apart", i, taken-last, period)
		}
		if i >= 200 && (!c.viaEcho || abs(taken-now) > uncertainty) {
			t.Fatalf("frame %d: by echo %v, %s off with a bound of %s", i, c.viaEcho, taken-now, uncertainty)
		}
		last = taken
	}
	if off := last - (100*time.Second + 399*period); abs(off) > us(1) {
		t.Fatalf("last sample is placed %s from when it was taken", off)
	}
}

func TestWithoutRepliesThePlacementIsTheOneWayOne(t *testing.T) {
	board := fakeBoard{boot: boardOffset, fastPPM: -30}
	plain, silent := sourceClock{}, sourceClock{twoWay: newEchoClock(time.Time{})}
	for i := 0; i < 2000; i++ {
		now := 100*time.Second + time.Duration(i)*ms(20)
		arrival := now + ms(2) + us(700*(i%5))
		wantTaken, wantUncertainty := plain.place(board.at(now), 0, arrival, ms(20))
		taken, uncertainty := silent.place(board.at(now), 0, arrival, ms(20))
		if taken != wantTaken || uncertainty != wantUncertainty || silent.viaEcho || silent.segment != plain.segment {
			t.Fatalf("frame %d: placed at %s within %s (by echo: %v), without an echo clock at %s within %s",
				i, taken, uncertainty, silent.viaEcho, wantTaken, wantUncertainty)
		}
	}
}

func TestMappingThatWentStaleGivesWayToTheOneWayEstimate(t *testing.T) {
	board := fakeBoard{boot: boardOffset}
	echo := newEchoClock(time.Time{})
	c := sourceClock{twoWay: echo}
	echo.add(board.exchange(100*time.Second, us(500), us(100), us(500)))
	if c.place(board.at(101*time.Second), 0, 101*time.Second+ms(3), time.Second); !c.viaEcho {
		t.Fatal("a one second old bracket was not used")
	}
	// The board stopped answering.
	now := 101*time.Second + echoWindow + time.Second
	if _, _, ok := echo.offsetAt(board.at(now), now); ok {
		t.Fatalf("a bracket older than %s still counts", echoWindow)
	}
	if c.place(board.at(now), 0, now+ms(3), time.Second); c.viaEcho || c.segment != 1 {
		t.Fatalf("stale mapping: by echo %v, segment %d", c.viaEcho, c.segment)
	}
}

func TestBoardRestartStartsASegmentAndDiscardsItsBrackets(t *testing.T) {
	board := fakeBoard{boot: boardOffset}
	echo := newEchoClock(time.Time{})
	c := sourceClock{twoWay: echo}
	for i := 0; i < 5; i++ {
		now := time.Duration(100+2*i) * time.Second
		echo.add(board.exchange(now-ms(1), us(600), us(100), us(400)))
		c.place(board.at(now), 0, now+ms(3), time.Second)
	}
	if !c.viaEcho || c.segment != 1 || len(echo.brackets) != 5 {
		t.Fatalf("before the restart: by echo %v, segment %d, %d brackets", c.viaEcho, c.segment, len(echo.brackets))
	}

	// The board restarts; its first frame arrives before any new reply.
	board = fakeBoard{boot: 110 * time.Second}
	now := 111 * time.Second
	taken, _ := c.place(board.at(now), 0, now+ms(3), time.Second)
	if c.segment != 2 || c.viaEcho || len(echo.brackets) != 0 {
		t.Fatalf("after the restart: segment %d, by echo %v, %d brackets", c.segment, c.viaEcho, len(echo.brackets))
	}
	if taken != now+ms(3) {
		t.Fatalf("first frame after the restart is placed %s late, want its own transit, 3ms", taken-now)
	}
	// With a reply from the restarted board the mapping is two-way again.
	now = 112 * time.Second
	echo.add(board.exchange(now-ms(1), us(600), us(100), us(400)))
	taken, uncertainty := c.place(board.at(now), 0, now+ms(3), time.Second)
	if !c.viaEcho || c.segment != 2 || abs(taken-now) > uncertainty || uncertainty > us(600) {
		t.Fatalf("after a new reply: by echo %v, segment %d, %s off with a bound of %s", c.viaEcho, c.segment, taken-now, uncertainty)
	}
}

// The reply of a restarted board can also come before its first frame.
func TestBracketThatContradictsTheOthersReplacesThem(t *testing.T) {
	board := fakeBoard{boot: boardOffset}
	echo := newEchoClock(time.Time{})
	for i := 0; i < 5; i++ {
		echo.add(board.exchange(time.Duration(100+2*i)*time.Second, us(600), us(100), us(400)))
	}
	restarted := fakeBoard{boot: 110 * time.Second}
	echo.add(restarted.exchange(111*time.Second, us(600), us(100), us(400)))
	if len(echo.brackets) != 1 {
		t.Fatalf("%d brackets after the board's clock restarted, want only the one taken since", len(echo.brackets))
	}
	offset, uncertainty, ok := echo.offsetAt(restarted.at(112*time.Second), 112*time.Second)
	if !ok || abs(offset-restarted.boot) > uncertainty {
		t.Fatalf("offset %s within %s (ok %v), want %s", offset, uncertainty, ok, restarted.boot)
	}
}

func TestSlowRepliesDoNotMoveTheEstimate(t *testing.T) {
	board := fakeBoard{boot: boardOffset, fastPPM: 25}
	clean, noisy := newEchoClock(time.Time{}), newEchoClock(time.Time{})
	for k := 0; k < 30; k++ {
		at := time.Duration(100+2*k) * time.Second
		if k%6 != 5 {
			tight := board.exchange(at, us(900)+us(50*(k%3)), us(120), us(700))
			clean.add(tight)
			noisy.add(tight)
		} else {
			// No fast reply for this ping, only a slow one.
			noisy.add(board.exchange(at, ms(35), us(120), ms(4)))
		}
		// And a retransmitted one beside every fast reply.
		noisy.add(board.exchange(at+ms(300), ms(2), us(120), ms(60)))
	}
	if len(noisy.brackets) <= len(clean.brackets) {
		t.Fatalf("%d brackets with the slow replies, %d without", len(noisy.brackets), len(clean.brackets))
	}
	now := 159 * time.Second
	want, wantUncertainty, _ := clean.offsetAt(board.at(now), now)
	got, uncertainty, ok := noisy.offsetAt(board.at(now), now)
	if !ok || abs(got-want) > us(1) || uncertainty > wantUncertainty {
		t.Fatalf("offset %s within %s with slow replies, %s within %s without", got, uncertainty, want, wantUncertainty)
	}
	if truth := now - board.at(now); abs(got-truth) > uncertainty || uncertainty > us(1500) {
		t.Fatalf("offset is %s off with a bound of %s", got-truth, uncertainty)
	}
}

func TestMappingThatPlacesAFrameAfterItsArrivalIsNotUsed(t *testing.T) {
	board := fakeBoard{boot: boardOffset}
	echo := newEchoClock(time.Time{})
	c := sourceClock{twoWay: echo}
	// Something answered with a clock that is not the one the frames carry.
	echo.add(fakeBoard{boot: boardOffset + time.Second}.exchange(100*time.Second, us(500), us(100), us(500)))
	now := 101 * time.Second
	taken, _ := c.place(board.at(now), 0, now+ms(3), time.Second)
	if c.viaEcho || taken != now+ms(3) {
		t.Fatalf("by echo %v, placed %s after the frame was taken", c.viaEcho, taken-now)
	}
}

// frameBy places one frame of the channel b has open, taken by a board whose
// clock started at boot, and returns how that is reported.
func frameBy(t *testing.T, b *Bridge, boot, taken time.Time) (timing, map[string]string) {
	t.Helper()
	var ch *Channel
	b.mu.Lock()
	for c := range b.channels {
		ch = c
	}
	b.mu.Unlock()
	// The reading arrives 2 ms after the board stamped it.
	got := ch.place(&sensorlink.SensorFrame{Seq: 1, TsUs: uint64(taken.Sub(boot).Microseconds()), Payload: f32le(20)}, taken.Add(ms(2)))
	return got, decodeTiming(t, got.encode("f", "/t", "asset:7")).values
}

func TestSourceThatAnswersPingsIsPlacedTwoWay(t *testing.T) {
	b, _ := testBridge()
	_, _, release, bracketed := b.MountClocked(mcusource.SensorPairing{SourceAssetID: 7, Name: "porch"},
		[]*sensorlinkpb.SensorDescriptor{temperatureChannel(3, "temperature")})
	defer release()
	// The board booted a minute ago. It had the ping 300 us after it was
	// sent, held it 100 us, and the answer took 500 us.
	now := time.Now()
	boot := now.Add(-time.Minute)
	bracketed(sensorlink.ClockBracket{Sent: now, Received: now.Add(us(900)),
		PeerRx: time.Minute + us(300), PeerTx: time.Minute + us(400)})

	taken := now.Add(time.Second)
	got, values := frameBy(t, b, boot, taken)
	if !got.placed || !got.twoWay || got.segment != 1 {
		t.Fatalf("placed %v, two-way %v, segment %d", got.placed, got.twoWay, got.segment)
	}
	// Half the 800 us on the way, plus drift over the second since.
	if off := got.stamp.Sub(taken); abs(off) > got.mapping || got.mapping < us(499) || got.mapping > us(500) {
		t.Fatalf("placed %s from when the reading was taken, with a bound of %s", off, got.mapping)
	}
	if values["mapping_method"] != "two_way_echo" || values["mapping_uncertainty_nanos"] != strconv.FormatInt(int64(got.mapping), 10) {
		t.Fatalf("timing values %v", values)
	}
}

func TestSourceThatAnswersNoPingIsPlacedOneWay(t *testing.T) {
	for _, clocked := range []bool{true, false} {
		b, _ := testBridge()
		pairing := mcusource.SensorPairing{SourceAssetID: 7, Name: "porch"}
		channels := []*sensorlinkpb.SensorDescriptor{temperatureChannel(3, "temperature")}
		release := func() {}
		if clocked {
			// A transport that pings, and firmware that answers none.
			_, _, release, _ = b.MountClocked(pairing, channels)
		} else {
			_, _, release = b.Mount(pairing, channels)
		}
		now := time.Now()
		got, values := frameBy(t, b, now.Add(-time.Minute), now)
		release()
		// Placed at its arrival: the first frame is the fastest so far.
		if !got.placed || got.twoWay || got.stamp.Sub(now) != ms(2) || got.mapping != 0 || values["mapping_method"] != "one_way_arrival" {
			t.Fatalf("clocked %v: two-way %v, %s after the reading was taken, bound %s, values %v",
				clocked, got.twoWay, got.stamp.Sub(now), got.mapping, values)
		}
	}
}
