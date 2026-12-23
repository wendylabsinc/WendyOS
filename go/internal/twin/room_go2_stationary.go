package twin

import (
	"encoding/json"
	"math"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

type displayMotion struct {
	at, received, quietSince time.Time
	quiet                    bool
}

func parseDisplayMotion(p *pb.UnitreeTopicMessage, now time.Time) (displayMotion, bool) {
	var msg struct {
		Topic string
		Data  struct {
			Stamp    struct{ Sec, Nanosec int64 }
			Velocity []float64
			YawSpeed *float64                      `json:"yaw_speed"`
			IMU      struct{ Gyroscope []float64 } `json:"imu_state"`
		}
	}
	if p == nil || p.Topic != sitenav.PoseTopic || p.Binary || len(p.Data) > 64<<10 || json.Unmarshal(p.Data, &msg) != nil || msg.Topic != p.Topic {
		return displayMotion{}, false
	}
	m := msg.Data
	at, received := time.Unix(m.Stamp.Sec, m.Stamp.Nanosec), time.Unix(0, p.ReceivedUnixNanos)
	if m.Stamp.Nanosec < 0 || m.Stamp.Nanosec >= 1e9 || !sitenav.Fresh(at, now) || !sitenav.Fresh(received, now) || len(m.Velocity) != 3 || m.YawSpeed == nil || len(m.IMU.Gyroscope) != 3 {
		return displayMotion{}, false
	}
	angular := math.Sqrt(m.IMU.Gyroscope[0]*m.IMU.Gyroscope[0] + m.IMU.Gyroscope[1]*m.IMU.Gyroscope[1] + m.IMU.Gyroscope[2]*m.IMU.Gyroscope[2])
	quiet := math.Hypot(m.Velocity[0], m.Velocity[1]) < .06 && math.Abs(m.Velocity[2]) < .12 && math.Abs(*m.YawSpeed) < .065 && angular < .09
	return displayMotion{at: at, received: received, quiet: quiet}, true
}

func (t *go2DisplayTrack) acceptMotion(p *pb.UnitreeTopicMessage, now time.Time) {
	m, ok := parseDisplayMotion(p, now)
	old := t.motion
	if ok && m.at.Equal(old.at) {
		return
	}
	continuous := ok && m.at.After(old.at) && m.received.After(old.received) && m.at.Sub(old.at) <= sitenav.MaxAge && m.received.Sub(old.received) <= sitenav.MaxAge
	if !continuous || !m.quiet {
		if t.anchor != nil && t.anchor.held {
			t.anchor = nil
		}
		t.searchCandidate = nil
	}
	if m.quiet {
		m.quietSince = m.at
		if old.quiet && continuous {
			m.quietSince = old.quietSince
		}
	}
	t.motion = m
}

func (t *go2DisplayTrack) lockEvidence(now time.Time) bool {
	return t.ctx.Err() == nil && sitenav.Fresh(t.latest.at, now) && sitenav.Fresh(t.latest.received, now) && t.motion.quiet &&
		sitenav.Fresh(t.motion.at, now) && sitenav.Fresh(t.motion.received, now) && t.motion.at.Sub(t.motion.quietSince) >= 500*time.Millisecond
}

func (t *go2DisplayTrack) lockStationary(appearance []byte, now time.Time) {
	a := t.anchor
	if a != nil && a.aisle != nil && len(appearance) == 32*18 {
		a.appearance = appearance
		a.verifiedOdom = a.odom
		a.sceneAt = a.checked
		a.held = t.lockEvidence(now)
	}
}

func (t *go2DisplayTrack) stationaryRoomLocked(frame, digest string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	a := t.anchor
	return a != nil && a.held && strings.EqualFold(a.frame, frame) && a.digest == digest && t.lockEvidence(now)
}

const sceneCheckInterval = 30 * time.Second
const sceneGrace = 60 * time.Second

// Verify appearance independently of odometry. A missing keyframe or a person
// briefly crossing the lens does not trigger a new room registration.
func (t *go2DisplayTrack) checkStationaryScene(a *displayAnchor, r twinrobot.SensorReading) {
	now := time.Now()
	t.mu.Lock()
	if t.anchor != a || !a.held {
		t.mu.Unlock()
		return
	}
	if now.Sub(a.sceneAt) >= sceneGrace {
		t.anchor = nil
		t.searchCandidate = nil
		t.mu.Unlock()
		return
	}
	shifted := !closeDisplayPose(a.verifiedOdom, t.latest.roomGo2Pose, .07, 3)
	if shifted && a.driftSince.IsZero() {
		a.driftSince = now
	}
	if !shifted {
		a.driftSince = time.Time{}
	}
	if (now.Sub(a.sceneAt) < sceneCheckInterval && !shifted) || now.Sub(a.timeOfSceneAttempt) < time.Second {
		t.mu.Unlock()
		return
	}
	a.timeOfSceneAttempt = now
	t.mu.Unlock()
	view := observedCameraScene(t.ctx, r)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.acceptStationaryScene(a, view, r.DisplayCameraReceived, time.Now())
}

func (t *go2DisplayTrack) acceptStationaryScene(a *displayAnchor, view []byte, received, now time.Time) {
	if t.anchor != a || !a.held || !sitenav.Fresh(received, now) || !received.After(a.sceneAt) || !matchScene(view, view) {
		return
	}
	if matchScene(a.appearance, view) {
		a.verifiedOdom = t.latest.roomGo2Pose
		a.sceneAt = received
		a.mismatchAt = time.Time{}
		a.driftSince = time.Time{}
		return
	}
	// Require two informative, independently advancing contradictory views.
	if a.mismatchAt.IsZero() || received.Sub(a.mismatchAt) > 10*time.Second {
		a.mismatchAt = received
		return
	}
	if received.Sub(a.mismatchAt) >= 2*time.Second {
		t.anchor = nil
		t.searchCandidate = nil
	}
}
