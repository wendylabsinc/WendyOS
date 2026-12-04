package ros2sensor

import (
	"math"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
)

// FrameClock places the times one channel of a SensorLink source stamps its
// frames with on this device's clock, for a channel that is not published to
// ROS 2: a camera. It is the mapping a published channel is placed by
// (sourceClock, and echoClock for a source that answers pings), one frame of
// one sample at a time. It is safe for concurrent use.
type FrameClock struct {
	opened time.Time
	echo   *echoClock

	mu    sync.Mutex
	clock sourceClock
}

// NewFrameClock starts a mapping at opened, the device's time now.
func NewFrameClock(opened time.Time) *FrameClock {
	echo := newEchoClock(opened)
	return &FrameClock{opened: opened, echo: echo, clock: sourceClock{twoWay: echo}}
}

// Bracketed takes one ping the source answered.
func (c *FrameClock) Bracketed(b sensorlink.ClockBracket) {
	c.echo.add(bracket{sent: b.Sent.Sub(c.opened), received: b.Received.Sub(c.opened), boardRx: b.PeerRx, boardTx: b.PeerTx})
}

// Place returns when a frame its source stamped tsUs was taken, on this
// device's clock. arrival is when the frame got here and period the time
// between the source's frames, zero when not known. placed is false for a
// frame its source did not stamp, or stamped with what cannot be a time:
// nothing is known of it but its arrival, which is then returned.
//
// within is how well taken is known. It covers the link's transit time only
// when echoed, when a ping its source answered placed the frame; otherwise the
// transit time of the fastest frame is unmeasured and left out (sourceClock).
func (c *FrameClock) Place(tsUs uint64, arrival time.Time, period time.Duration) (taken time.Time, within time.Duration, echoed, placed bool) {
	if tsUs == 0 || tsUs > math.MaxInt64/uint64(time.Microsecond) {
		return arrival, 0, false, false
	}
	steady := arrival.Sub(c.opened)
	c.mu.Lock()
	at, within := c.clock.place(time.Duration(tsUs)*time.Microsecond, 0, steady, period)
	echoed = c.clock.viaEcho
	c.mu.Unlock()
	return arrival.Add(at - steady), within, echoed, true
}
