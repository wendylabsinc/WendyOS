package ros2sensor

import (
	"context"
	"encoding/binary"
	"math"
	"net"
	"sort"
	"sync"
	"time"

	"go.uber.org/zap"
)

// The clock echo of Wendy Lite (its wendy_clock_echo component): a UDP
// datagram to the board, answered with the board's clock at the moment the
// request came in and at the moment the answer left. All integers are
// little-endian.
//
//	request, 16 bytes:  "WCE1", sequence (4), the sender's own time (8)
//	reply, 40 bytes:    the request, then the board's receive time (8) and
//	                    transmit time (8) in microseconds since its boot, and
//	                    the board's id (8)
//
// The board's times are read from the clock it stamps SensorLink frames with.
const (
	echoPort       = 5890
	echoMagic      = "WCE1"
	echoRequestLen = 16
	echoReplyLen   = 40

	// echoEvery is the time between two requests once the first few, sent
	// echoBurstGap apart when the source connects, have gone out.
	echoEvery    = 2 * time.Second
	echoBurst    = 8
	echoBurstGap = 100 * time.Millisecond
	echoTimeout  = 250 * time.Millisecond

	// echoWindow is how long a bracket is kept, and echoBucket the stretch of
	// board time out of which only the tightest bracket is fitted.
	echoWindow = 60 * time.Second
	echoBucket = 2 * time.Second
	// echoFresh is how old the newest bracket may be for the mapping to be
	// used: a board that stopped answering is placed one-way again.
	echoFresh = 10 * time.Second
	// echoFloor is the least a bracket is taken to bound the offset by,
	// however short its round trip reads: the two clocks are read in whole
	// microseconds, some time before and after the datagram is on the wire.
	echoFloor = 50 * time.Microsecond
)

// bracket is one echo exchange. The request left this device at sent and the
// reply came back at received, both on the device's clock; the board had the
// request from boardRx to boardTx on its own.
//
// The board's clock read boardRx somewhere between sent and received, so the
// offset between the clocks is that of the two midpoints, give or take half
// the time the exchange spent on the network. That bound holds however
// unevenly the time was split between the way there and the way back.
type bracket struct {
	sent, received   time.Duration
	boardRx, boardTx time.Duration
}

// board is the board's time at the middle of the exchange.
func (b bracket) board() time.Duration { return b.boardRx + (b.boardTx-b.boardRx)/2 }

// offset is what the board's clock has to be moved by to read the device's.
func (b bracket) offset() time.Duration { return b.sent + (b.received-b.sent)/2 - b.board() }

// bound is how far offset may be from the truth: half the round trip.
func (b bracket) bound() time.Duration {
	return max(((b.received-b.sent)-(b.boardTx-b.boardRx))/2, echoFloor)
}

// drifted is how far two clocks may have moved apart over d.
func drifted(d time.Duration) time.Duration {
	return max(d, -d) * clockDriftPPM / 1_000_000
}

// echoClock maps a board's clock to this device's from the brackets of the
// last minute. It is safe for concurrent use: the channels of one source
// share it with the client that feeds it.
//
// The method is that of the sound-sync work of the November 2026 hackathon.
// The brackets with the shortest round trip are the ones that say most, so of
// each two seconds only the tightest counts, and a line is fitted through
// those, weighted towards the tight ones: its height is the offset and its
// slope the drift between the two crystals.
//
// Every bracket also bounds the offset, by its own bound plus what the clocks
// may have drifted since. The fitted offset is kept inside all of those
// bounds, and how far it is from the nearest edge of them is its uncertainty.
type echoClock struct {
	// epoch is the instant device times are counted from.
	epoch time.Time

	mu       sync.Mutex
	brackets []bracket
	// The fitted line: offset = base + level + slope*(board time - ref).
	ref, base    time.Duration
	level, slope float64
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
	e.fit()
}

// fit draws the line through the tightest bracket of each bucket, leaving out
// those of a bucket that only held slow replies.
func (e *echoClock) fit() {
	best := map[time.Duration]bracket{}
	tightest := e.brackets[0].bound()
	for _, b := range e.brackets {
		k := b.board() / echoBucket
		if cur, ok := best[k]; !ok || b.bound() < cur.bound() {
			best[k] = b
		}
		tightest = min(tightest, b.bound())
	}
	points := make([]bracket, 0, len(best))
	for _, b := range best {
		if b.bound() <= 2*tightest {
			points = append(points, b)
		}
	}
	sort.Slice(points, func(i, j int) bool { return points[i].board() < points[j].board() })
	last := points[len(points)-1]
	e.ref, e.base, e.level, e.slope = last.board(), last.offset(), 0, 0
	if len(points) < 3 {
		// Too few for a slope: the tightest bracket as it is.
		for _, p := range points {
			if p.bound() <= tightest {
				e.ref, e.base = p.board(), p.offset()
			}
		}
		return
	}
	var sw, sx, sy, sxx, sxy float64
	for _, p := range points {
		w := 1 / float64(p.bound())
		x, y := float64(p.board()-e.ref), float64(p.offset()-e.base)
		sw += w
		sx += w * x
		sy += w * y
		sxx += w * x * x
		sxy += w * x * y
	}
	if den := sw*sxx - sx*sx; den != 0 {
		e.slope = (sw*sxy - sx*sy) / den
	}
	// A slope no pair of crystals has is a bad fit, not drift.
	if math.Abs(e.slope) > clockDriftPPM/1e6 {
		e.slope = 0
	}
	e.level = (sy - e.slope*sx) / sw
}

// offsetAt is what a time the board read as source has to be moved by to be
// on the device's clock, and how far that may be from the truth. arrival is
// the device's time now. ok is false when there is no bracket recent enough
// to go by.
func (e *echoClock) offsetAt(source, arrival time.Duration) (offset, uncertainty time.Duration, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := len(e.brackets)
	if n == 0 || arrival-e.brackets[n-1].received > echoFresh {
		return 0, 0, false
	}
	lo, hi := time.Duration(math.MinInt64), time.Duration(math.MaxInt64)
	for _, b := range e.brackets {
		slack := b.bound() + drifted(source-b.board())
		lo, hi = max(lo, b.offset()-slack), min(hi, b.offset()+slack)
	}
	if lo > hi {
		return 0, 0, false
	}
	fitted := e.base + time.Duration(math.Round(e.level+e.slope*float64(source-e.ref)))
	offset = min(max(fitted, lo), hi)
	return offset, max(offset-lo, hi-offset), true
}

// runEcho exchanges clock echoes with the board at addr until ctx is done,
// and hands every answered one to est. Device times are read from now and
// counted from est's epoch, as the arrival of a frame is. A board that does
// not answer costs one small datagram per request and nothing else.
func runEcho(ctx context.Context, addr string, est *echoClock, now func() time.Time, every time.Duration, logger *zap.Logger) {
	conn, err := net.Dial("udp", addr)
	if err != nil {
		logger.Debug("clock echo is not available", zap.String("address", addr), zap.Error(err))
		return
	}
	defer conn.Close()
	since := func() time.Duration { return now().Sub(est.epoch) }
	wait := time.NewTimer(0)
	defer wait.Stop()
	answered := false
	for seq := uint32(1); ; seq++ {
		select {
		case <-ctx.Done():
			return
		case <-wait.C:
		}
		if b, err := echoExchange(conn, seq, since); err == nil {
			est.add(b)
			if !answered {
				answered = true
				logger.Info("sensor source answers clock echoes; its samples are placed by a two-way clock mapping",
					zap.String("address", addr), zap.Duration("round_trip", 2*b.bound()))
			}
		}
		if seq < echoBurst {
			wait.Reset(min(echoBurstGap, every))
		} else {
			wait.Reset(every)
		}
	}
}

// echoExchange sends one request and waits for its reply. since reads the
// device's clock; it is read right before the request is handed to the
// network and right after the reply comes out of it.
func echoExchange(conn net.Conn, seq uint32, since func() time.Duration) (bracket, error) {
	var req [echoRequestLen]byte
	copy(req[:], echoMagic)
	binary.LittleEndian.PutUint32(req[4:], seq)
	sent := since()
	binary.LittleEndian.PutUint64(req[8:], uint64(sent))
	if _, err := conn.Write(req[:]); err != nil {
		return bracket{}, err
	}
	_ = conn.SetReadDeadline(time.Now().Add(echoTimeout))
	var buf [64]byte
	for {
		n, err := conn.Read(buf[:])
		received := since()
		if err != nil {
			return bracket{}, err
		}
		rx, tx := binary.LittleEndian.Uint64(buf[16:]), binary.LittleEndian.Uint64(buf[24:])
		const most = math.MaxInt64 / uint64(time.Microsecond)
		if n < echoReplyLen || string(buf[:4]) != echoMagic || binary.LittleEndian.Uint32(buf[4:]) != seq || rx > most || tx > most {
			continue // not a reply, or the late reply to an earlier request
		}
		return bracket{sent: sent, received: received,
			boardRx: time.Duration(rx) * time.Microsecond, boardTx: time.Duration(tx) * time.Microsecond}, nil
	}
}
