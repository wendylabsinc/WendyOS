package twin

import (
	"encoding/json"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// The paired low-frequency feed has no capture timestamp. Its roll and pitch
// are also present on the independently timestamped sport-state stream. The
// two yaw values use different frames and cannot identify a matching sample.
type bridgeAttitude struct {
	angles   [2]float64
	received time.Time
	captured time.Time
}

type bridgeThermalPairs struct {
	poses      [8]bridgeAttitude
	index      int
	pending    bridgeAttitude
	latestPose time.Time
	previous   bridgeAttitude
}

func bridgeAngles(rpy []float64) ([2]float64, bool) {
	if len(rpy) != 3 {
		return [2]float64{}, false
	}
	for _, v := range rpy {
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > math.Pi {
			return [2]float64{}, false
		}
	}
	return [2]float64{rpy[0], rpy[1]}, true
}

func (p *bridgeThermalPairs) observePose(raw []byte, received time.Time) {
	var m struct {
		Topic string
		Data  struct {
			Stamp struct {
				Sec     int64
				Nanosec int64
			}
			IMU struct{ RPY []float64 } `json:"imu_state"`
		}
	}
	if json.Unmarshal(raw, &m) != nil || m.Topic != sitenav.PoseTopic {
		return
	}
	angles, ok := bridgeAngles(m.Data.IMU.RPY)
	s := m.Data.Stamp
	if !ok || s.Sec <= 0 || s.Nanosec < 0 || s.Nanosec >= 1e9 {
		return
	}
	captured := time.Unix(s.Sec, s.Nanosec)
	if !captured.After(p.latestPose) || received.Sub(captured).Abs() > 100*time.Millisecond {
		return
	}
	p.latestPose = captured
	p.poses[p.index] = bridgeAttitude{angles, received, captured}
	p.index = (p.index + 1) % len(p.poses)
}

func (p *bridgeThermalPairs) matchedStamp() time.Time {
	low := p.pending
	if low.received.IsZero() {
		return time.Time{}
	}
	for _, pose := range p.poses {
		if pose.received.IsZero() || low.angles != pose.angles || low.received.Sub(pose.received).Abs() > 50*time.Millisecond ||
			!pose.captured.After(p.previous.captured) || !low.received.After(p.previous.received) {
			continue
		}
		// A repeated attitude, including a frozen thermal packet paired with
		// advancing pose timestamps, cannot renew the thermal lease.
		if !p.previous.received.IsZero() && low.angles == p.previous.angles {
			continue
		}
		previous := p.previous
		p.previous = bridgeAttitude{low.angles, low.received, pose.captured}
		p.pending = bridgeAttitude{}
		if previous.received.IsZero() || low.received.Sub(previous.received) > time.Second {
			return time.Time{}
		}
		stamp := low.received
		if pose.received.Before(stamp) {
			stamp = pose.received
		}
		if pose.captured.Before(stamp) {
			stamp = pose.captured
		}
		return stamp
	}
	return time.Time{}
}
