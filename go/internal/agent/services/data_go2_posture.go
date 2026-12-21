package services

import (
	"encoding/json"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
)

const (
	go2PostureTopic = "rt/lf/sportmodestate"
	go2PostureGap   = 200 * time.Millisecond
	go2PostureHold  = 500 * time.Millisecond
)

// These fields qualify camera projections only. Body height is measured at
// the robot, before applying any camera mount offset.
type go2FramePosture struct {
	StandingStill bool     `json:"go2_standing_still"`
	HeightM       *float64 `json:"go2_height_m,omitempty"`
	PitchRad      *float64 `json:"go2_pitch_rad,omitempty"`
	RollRad       *float64 `json:"go2_roll_rad,omitempty"`
}

// One window per subscription. Keep only the latest measurement and the
// start of the stationary interval, never the source packets.
type go2PostureWindow struct {
	latest                     go2FramePosture
	captured, received         time.Time
	firstCapture, firstReceipt time.Time
	x, y, yaw                  float64
}

func go2PostureVector(v []*float64) bool {
	// A null element must not decode as a measured zero.
	return len(v) == 3 && v[0] != nil && v[1] != nil && v[2] != nil
}

func go2CaptureFresh(captured, at time.Time) bool {
	// Match the gateway's odometry clock tolerance. Receipt alone cannot
	// establish freshness when a buffered sensor stream catches up.
	age := at.Sub(captured)
	return age >= -50*time.Millisecond && age <= 750*time.Millisecond
}

func (w *go2PostureWindow) observe(m unitree.TopicMessage) {
	if m.Topic != go2PostureTopic {
		return
	}
	var envelope struct {
		Topic string
		Data  struct {
			Stamp              struct{ Sec, Nanosec *int64 }
			BodyHeight         *float64 `json:"body_height"`
			Position, Velocity []*float64
			YawSpeed           *float64                            `json:"yaw_speed"`
			IMU                struct{ RPY, Gyroscope []*float64 } `json:"imu_state"`
		}
	}
	if m.Binary || m.Received.IsZero() || len(m.Data) > 64<<10 || json.Unmarshal(m.Data, &envelope) != nil || envelope.Topic != go2PostureTopic {
		*w = go2PostureWindow{}
		return
	}
	d := envelope.Data
	stamp, position, velocity := d.Stamp, d.Position, d.Velocity
	rpy, gyro := d.IMU.RPY, d.IMU.Gyroscope
	if stamp.Sec == nil || *stamp.Sec <= 0 || stamp.Nanosec == nil || *stamp.Nanosec < 0 || *stamp.Nanosec >= 1e9 ||
		d.BodyHeight == nil || d.YawSpeed == nil || !go2PostureVector(position) || !go2PostureVector(velocity) ||
		!go2PostureVector(rpy) || !go2PostureVector(gyro) {
		*w = go2PostureWindow{}
		return
	}
	captured := time.Unix(*stamp.Sec, *stamp.Nanosec)
	if !go2CaptureFresh(captured, m.Received) || !captured.After(w.captured) || !m.Received.After(w.received) {
		*w = go2PostureWindow{}
		return
	}
	// Sport mode numbers alone do not describe the physical posture. Check
	// height against odometry and use measured linear and angular motion.
	h := *d.BodyHeight
	standing := h >= .25 && h <= .42 && math.Abs(h-*position[2]) <= .06 && math.Hypot(*rpy[0], *rpy[1]) <= .12
	quiet := math.Hypot(*velocity[0], *velocity[1]) < .06 && math.Abs(*velocity[2]) < .12 && math.Abs(*d.YawSpeed) < .065 &&
		math.Hypot(math.Hypot(*gyro[0], *gyro[1]), *gyro[2]) < .09
	w.latest = go2FramePosture{HeightM: d.BodyHeight, PitchRad: rpy[1], RollRad: rpy[0]}
	if !standing || !quiet {
		w.firstCapture = time.Time{}
	} else if w.firstCapture.IsZero() || captured.Sub(w.captured) > go2PostureGap || m.Received.Sub(w.received) > go2PostureGap ||
		math.Hypot(*position[0]-w.x, *position[1]-w.y) > .05 || math.Abs(math.Remainder(*rpy[2]-w.yaw, 2*math.Pi)) > .05 {
		w.firstCapture, w.firstReceipt = captured, m.Received
		w.x, w.y, w.yaw = *position[0], *position[1], *rpy[2]
	} else {
		w.latest.StandingStill = captured.Sub(w.firstCapture) >= go2PostureHold && m.Received.Sub(w.firstReceipt) >= go2PostureHold
	}
	w.captured, w.received = captured, m.Received
}

func (w *go2PostureWindow) at(frame time.Time) go2FramePosture {
	if w.received.IsZero() || frame.Before(w.received) || frame.Sub(w.received) > go2PostureGap || !go2CaptureFresh(w.captured, frame) {
		return go2FramePosture{}
	}
	return w.latest
}
