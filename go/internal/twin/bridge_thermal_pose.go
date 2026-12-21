package twin

import (
	"encoding/json"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// The compact Air has no temperature packet counter or capture stamp.
// Use the authenticated gateway's most recent lowstate receipt. Check
// that the stream advances independently from timestamped sport-state
// readings. The two IMUs do not sample at exactly the same instant.
type compactFreshness struct {
	lowAngles                  [2]float64
	lowReceived                time.Time
	poseReceived, poseCaptured time.Time
	poseAdvanced               bool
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

func (p *compactFreshness) observePose(raw []byte, received time.Time) {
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
	_, ok := bridgeAngles(m.Data.IMU.RPY)
	s := m.Data.Stamp
	if !ok || s.Sec <= 0 || s.Nanosec < 0 || s.Nanosec >= 1e9 {
		return
	}
	captured := time.Unix(s.Sec, s.Nanosec)
	if !captured.After(p.poseCaptured) || !received.After(p.poseReceived) || received.Sub(captured).Abs() > 100*time.Millisecond {
		return
	}
	p.poseAdvanced = captured.Sub(p.poseCaptured) <= time.Second && received.Sub(p.poseReceived) <= time.Second
	p.poseCaptured, p.poseReceived = captured, received
}

func (p *compactFreshness) advancingLow(angles [2]float64, received time.Time) bool {
	if !received.After(p.lowReceived) || (!p.lowReceived.IsZero() && p.lowAngles == angles) {
		return false
	}
	progressed := received.Sub(p.lowReceived) <= time.Second
	p.lowReceived, p.lowAngles = received, angles
	return progressed
}

func (p *compactFreshness) livePose(now time.Time) bool {
	return p.poseAdvanced && !p.poseReceived.After(now) && sitenav.Fresh(p.poseReceived, now) && sitenav.Fresh(p.poseCaptured, now)
}
