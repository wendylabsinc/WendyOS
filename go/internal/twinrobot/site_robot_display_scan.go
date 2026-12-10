package twinrobot

import (
	"bytes"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	"math"
	"time"
)

// A changing accumulated map can register a stationary robot for display. Its
// rounded firmware time cannot synchronize a camera frame or authorize motion.
type displayScanSampler struct {
	first, last sitenav.Pose
	previous    sitenav.VoxelMap
	received    time.Time
}

func (s *displayScanSampler) pose(p sitenav.Pose) bool {
	reset := false
	if s.first.Captured.IsZero() || !p.Captured.After(s.last.Captured) || p.Captured.Sub(s.last.Captured) > 300*time.Millisecond || p.Position.Distance(s.first.Position) > .04 || math.Abs(math.Remainder(p.Yaw-s.first.Yaw, 2*math.Pi)) > .08 {
		reset = true
		s.first = p
		s.previous = sitenav.VoxelMap{}
	}
	s.last = p
	return reset
}
func (s *displayScanSampler) add(out *SensorReading, g sitenav.VoxelMap, received time.Time, offset time.Duration) {
	out.DisplayObserved = time.Time{}
	out.DisplayScan = sitenav.VoxelMap{}
	previous := s.previous
	s.previous = g
	prevTime := s.received
	s.received = received
	if len(previous.Occupancy) == 0 || bytes.Equal(g.Occupancy, previous.Occupancy) || !received.After(prevTime) || received.Sub(prevTime) > 400*time.Millisecond {
		return
	}
	if s.last.Captured.Sub(s.first.Captured) < 100*time.Millisecond || (s.last.Received.Sub(received)).Abs() > 150*time.Millisecond || (s.last.Captured.Sub(received)).Abs() > 200*time.Millisecond || math.Abs(s.last.Pitch) > .16 || math.Abs(s.last.Roll) > .16 {
		return
	}
	if g.CapturePrecision <= 0 || g.CapturePrecision > 1000 || g.CaptureSeconds <= 0 || g.CaptureSeconds < previous.CaptureSeconds || math.Abs(float64(s.last.Captured.Add(offset).UnixMilli())/1000-g.CaptureSeconds) > g.CapturePrecision/2+.25 {
		return
	}
	out.DisplayScan = g
	out.DisplayOdometry = s.last
	out.DisplayObserved = received
	if s.last.Captured.Before(received) {
		out.DisplayObserved = s.last.Captured
	}
}
