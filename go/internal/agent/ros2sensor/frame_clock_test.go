package ros2sensor

import (
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
)

func TestFrameClockPlacesAStampedFrameByTheSourcesTimeAndAnUnstampedOneAtItsArrival(t *testing.T) {
	opened := time.Now()
	c := NewFrameClock(opened)
	const period = 100 * time.Millisecond
	// The board booted 90 s after the mapping started; frames take 5 ms at
	// best and 80 ms at worst to get here.
	board := func(n int) time.Duration { return time.Duration(n) * period }
	transit := []time.Duration{ms(40), ms(5), ms(80), ms(60)}
	var taken []time.Time
	for i, delay := range transit {
		arrival := opened.Add(board(i+1) + boardOffset + delay)
		at, placed := c.Place(uint64(board(i+1)/time.Microsecond), arrival, period)
		if !placed {
			t.Fatalf("frame %d, stamped by its source, was not placed", i+1)
		}
		if at.After(arrival) {
			t.Fatalf("frame %d is placed %s after it arrived", i+1, at.Sub(arrival))
		}
		taken = append(taken, at)
	}
	if gap := taken[3].Sub(taken[2]); gap != period {
		t.Fatalf("frames the board took %s apart are placed %s apart, although one arrived 20ms sooner after it was taken", period, gap)
	}
	if late := taken[3].Sub(opened.Add(board(4) + boardOffset)); late != ms(5) {
		t.Fatalf("the last frame is placed %s after it was taken, want the fastest transit time, 5ms", late)
	}

	arrival := opened.Add(time.Hour)
	for _, tsUs := range []uint64{0, 1 << 63} {
		if at, placed := c.Place(tsUs, arrival, period); placed || !at.Equal(arrival) {
			t.Fatalf("a frame stamped %d is placed at %s (placed=%v), want its arrival", tsUs, at, placed)
		}
	}
}

func TestFrameClockPlacesByThePingsItsSourceAnswered(t *testing.T) {
	opened := time.Now()
	c := NewFrameClock(opened)
	// A ping the board had 2 ms after it was sent and answered at once, back
	// here 2 ms later: its clock read 10 s when this device's read 100.002 s.
	c.Bracketed(sensorlink.ClockBracket{
		Sent: opened.Add(100 * time.Second), Received: opened.Add(100*time.Second + ms(4)),
		PeerRx: 10 * time.Second, PeerTx: 10 * time.Second,
	})
	// A frame taken 1 s later that took 300 ms to arrive is placed when it
	// was taken, not 300 ms late as its arrival alone would have it.
	arrival := opened.Add(101*time.Second + ms(2) + ms(300))
	at, placed := c.Place(uint64(11*time.Second/time.Microsecond), arrival, 0)
	if want := opened.Add(101*time.Second + ms(2)); !placed || !at.Equal(want) {
		t.Fatalf("frame placed at %s after the mapping started (placed=%v), want %s", at.Sub(opened), placed, want.Sub(opened))
	}
}
