package ros2sensor

import (
	"sync"
	"time"
)

const (
	// echoWindow is how long a bracket counts. A source that stopped
	// answering is placed one-way again once its last bracket is this old.
	echoWindow = 20 * time.Second
	// echoFloor is the least a bracket is taken to bound the offset by,
	// however short its round trip reads: both clocks are read in whole
	// microseconds, some time before and after the message is on the wire.
	echoFloor = 50 * time.Microsecond
)

// bracket is one ping a source answered. It left this device at sent and the
// answer came back at received, both on the device's clock counted from the
// mapping's epoch; the board had the ping from boardRx to boardTx on its own.
//
// The board's clock read boardRx somewhere between sent and received, so the
// offset between the clocks is that of the two midpoints, give or take half
// the time the exchange spent on the way. That bound holds however unevenly
// the time was split between the way there and the way back.
type bracket struct {
	sent, received   time.Duration
	boardRx, boardTx time.Duration
}

// board is the board's time at the middle of the exchange.
func (b bracket) board() time.Duration { return b.boardRx + (b.boardTx-b.boardRx)/2 }

// offset is what the board's clock has to be moved by to read the device's.
func (b bracket) offset() time.Duration { return b.sent + (b.received-b.sent)/2 - b.board() }

// bound is how far offset may be from the truth: half the round trip, less
// the time the board held the ping.
func (b bracket) bound() time.Duration {
	return max(((b.received-b.sent)-(b.boardTx-b.boardRx))/2, echoFloor)
}

// drifted is how far two clocks may have moved apart over d.
func drifted(d time.Duration) time.Duration {
	return max(d, -d) * clockDriftPPM / 1_000_000
}

// echoClock maps a board's clock to this device's from the pings the board
// answered lately. It is safe for concurrent use: the channels of one source
// share it with the transport that feeds it.
//
// The idea is that of the sound-sync work of the November 2026 hackathon: the
// bracket with the shortest round trip says most. The offset is that
// bracket's, and its uncertainty the bracket's bound plus what the clocks may
// have drifted between the bracket and the time asked for.
type echoClock struct {
	// epoch is the instant device times are counted from.
	epoch time.Time

	mu       sync.Mutex
	brackets []bracket
}

func newEchoClock(epoch time.Time) *echoClock { return &echoClock{epoch: epoch} }

// reset forgets every bracket: the board's clock is no longer the one they
// were taken from.
func (e *echoClock) reset() {
	e.mu.Lock()
	e.brackets = nil
	e.mu.Unlock()
}

// add takes one more bracket into account. A bracket that the ones before
// cannot be reconciled with, because the board's clock went backwards or the
// offset moved by more than the bounds and drift allow, means the board's
// clock was set anew: the mapping starts over from that bracket.
func (e *echoClock) add(b bracket) {
	if b.received < b.sent || b.boardTx < b.boardRx || b.received-b.sent < b.boardTx-b.boardRx {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	kept := e.brackets[:0]
	for _, old := range e.brackets {
		apart := max(b.offset()-old.offset(), old.offset()-b.offset())
		if b.boardRx < old.boardRx || apart > b.bound()+old.bound()+drifted(b.board()-old.board()) {
			kept = kept[:0]
			break
		}
		if b.received-old.received <= echoWindow {
			kept = append(kept, old)
		}
	}
	e.brackets = append(kept, b)
}

// offsetAt is what a time the board read as source has to be moved by to be
// on the device's clock, and how far that may be from the truth. arrival is
// the device's time now. ok is false when no bracket is recent enough.
func (e *echoClock) offsetAt(source, arrival time.Duration) (offset, uncertainty time.Duration, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, b := range e.brackets {
		if arrival-b.received > echoWindow {
			continue
		}
		if within := b.bound() + drifted(source-b.board()); !ok || within < uncertainty {
			offset, uncertainty, ok = b.offset(), within, true
		}
	}
	return offset, uncertainty, ok
}
