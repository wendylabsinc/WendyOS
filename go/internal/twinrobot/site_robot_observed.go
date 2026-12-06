package twinrobot

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// ObservationRobotProfile adapts the standard site controller to a typed robot
// transport. Physical Go2 sessions retain their existing defaults. Lower command
// rates preserve body dimensions and fixed clearance margins. Turn stopping
// sweeps use the dispatched rate with the standard lease and braking allowance.
type ObservationRobotProfile struct {
	sitenav.BodyEnvelope
	WalkSpeed float64 `json:"walk_speed"`
	TurnSpeed float64 `json:"turn_speed"`
	MinHeight float64 `json:"min_height"`
	MaxHeight float64 `json:"max_height"`
	// G1Tracking requires timestamped 50 Hz odometry and a transport that
	// implements body-frame lateral velocity with the same bounded lease.
	G1Tracking   bool    `json:"g1_tracking"`
	LateralSpeed float64 `json:"lateral_speed"`
}

func (p ObservationRobotProfile) validate() error {
	finite := func(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
	if !p.BodyEnvelope.Valid() || !finite(p.WalkSpeed) || !finite(p.TurnSpeed) ||
		p.WalkSpeed <= 0 || p.WalkSpeed > sitenav.WalkingSpeed || p.TurnSpeed <= 0 || p.TurnSpeed > sitenav.TurningSpeed ||
		!finite(p.MinHeight) || !finite(p.MaxHeight) || p.MinHeight <= 0 || p.MaxHeight <= p.MinHeight || p.MaxHeight > p.Height {
		return errors.New("Invalid robot observation or motion profile.")
	}
	if !finite(p.LateralSpeed) || (p.G1Tracking && (p.LateralSpeed <= 0 || p.LateralSpeed > .3)) || (!p.G1Tracking && p.LateralSpeed != 0) {
		return errors.New("G1 tracking requires an explicit lateral speed at most 0.3 m/s.")
	}
	return nil
}

type ObservationMotionCommand struct {
	Kind              string  `json:"kind"`
	Forward           float64 `json:"forward"`
	Lateral           float64 `json:"lateral"`
	Yaw               float64 `json:"yaw"`
	LeaseMilliseconds int     `json:"lease_ms"`
	ExpiresUnixNanos  int64   `json:"expires_unix_nanos,omitempty"`
}

// ObservationCommandTransport must acknowledge STOP and enforce MOVE expiry
// independently of this process. It must not clamp or reinterpret velocities.
type ObservationCommandTransport func(context.Context, ObservationMotionCommand) error

// NewObservationRobot starts the existing site controller without a Go2 gRPC
// connection. No movement begins here. The caller supplies measured sensors,
// explicitly renews the operator lease with Snapshot, and owns one transport.
func NewObservationRobot(parent context.Context, profile ObservationRobotProfile, command ObservationCommandTransport) (*SiteRobot, error) {
	if err := profile.validate(); err != nil {
		return nil, err
	}
	if command == nil {
		return nil, errors.New("A robot command transport is required.")
	}
	ctx, cancel := context.WithCancel(parent)
	r := newSiteRobot(ctx, cancel, nil, "typed-observation-transport")
	r.observationProfile = &profile
	r.observed.Body = profile.BodyEnvelope
	r.observed.SetArrivalTiming(false)
	// This transport supports autonomous exploration only on observed floor.
	r.allowUnobservedFloor = false
	r.commandTransport = func(ctx context.Context, kind pb.UnitreeCommand, forward, lateral, yaw float64) error {
		if lateral != 0 && (!profile.G1Tracking || math.Abs(lateral) > profile.LateralSpeed) {
			return errors.New("Lateral movement unsupported by observation transport profile.")
		}
		lease := 500
		if profile.G1Tracking {
			lease = int(g1TrackingMoveLease / time.Millisecond)
		}
		c := ObservationMotionCommand{Forward: forward, Lateral: lateral, Yaw: yaw, LeaseMilliseconds: lease}
		switch kind {
		case pb.UnitreeCommand_UNITREE_COMMAND_MOVE:
			c.Kind = "move"
		case pb.UnitreeCommand_UNITREE_COMMAND_STOP:
			c.Kind = "stop"
		default:
			return errors.New("Command unsupported by observation transport.")
		}
		if profile.G1Tracking && kind == pb.UnitreeCommand_UNITREE_COMMAND_MOVE {
			c.ExpiresUnixNanos = time.Now().Add(g1TrackingMoveLease).UnixNano()
		}
		return command(ctx, c)
	}
	go r.run()
	return r, nil
}

// ReceiveObservation never renews operator authority. Invalid posture or a
// continuity break invalidates localization and stops the standard controller.
func (r *SiteRobot) ReceiveObservation(pose sitenav.Pose, up float64, points []sitenav.Vertex) error {
	waiting := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastObservationLockWaitMS = time.Since(waiting).Seconds() * 1000
	if err := r.receiveOdometryLocked(pose, up); err != nil {
		return err
	}
	return r.receiveCloudLocked(points, pose.Captured, pose.Received)
}

// ReceiveOdometry accepts independently timestamped G1 odometry. It never
// renews authority or cloud freshness, and cannot restore a stopped operation.
func (r *SiteRobot) ReceiveOdometry(pose sitenav.Pose, up float64) error {
	waiting := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastObservationLockWaitMS = time.Since(waiting).Seconds() * 1000
	if !r.g1Tracking() {
		return errors.New("Independent odometry requires the G1 tracking profile.")
	}
	return r.receiveOdometryLocked(pose, up)
}

func (r *SiteRobot) receiveOdometryLocked(pose sitenav.Pose, up float64) error {
	if r.observationProfile == nil || r.closed || r.ctx.Err() != nil {
		return errors.New("Observation transport is closed.")
	}
	now := time.Now()
	r.lastPosePacket = now
	profile := r.observationProfile
	if err := r.observed.ReceivePose(pose, up, profile.MinHeight, profile.MaxHeight, now); err != nil {
		if sitenav.TransientPoseError(err) && r.observed.Ready(now) == nil {
			return err
		}
		r.message = err.Error()
		if !sitenav.TransientPoseError(err) {
			r.poseEpoch++
			r.poseHistory = nil
			r.fusionTracker = sitenav.PoseTracker{}
			r.localizations = nil
			r.frame = ""
			r.observed.Pose = sitenav.Pose{}
			r.observed.ClearCloud("Waiting for a new scan after the robot pose changed.")
		}
		if r.moving {
			r.stopLocked()
		}
		return err
	}
	r.poseHistory = append(r.poseHistory, pose)
	if len(r.poseHistory) > 128 {
		r.poseHistory = r.poseHistory[len(r.poseHistory)-128:]
	}
	return nil
}

func (r *SiteRobot) receiveCloudLocked(points []sitenav.Vertex, captured, received time.Time) error {
	if r.observationProfile == nil || r.closed || r.ctx.Err() != nil {
		return errors.New("Observation transport is closed.")
	}
	r.typedCloudSequence++
	started := time.Now()
	defer func() { r.lastCloudProcessingMS = time.Since(started).Seconds() * 1000 }()
	err := r.observed.ReceiveCloud(points, captured, received, started, .05)
	if err == nil {
		err = r.observed.Ready(time.Now())
	}
	if err != nil {
		r.message = err.Error()
		if r.moving {
			r.stopForReplanLocked()
		}
		return err
	}
	if !r.moving && !r.stopUnconfirmed && r.motionFailure == "" {
		r.message = "Live LiDAR and odometry."
	}
	return nil
}

func (r *SiteRobot) walkingSpeed() float64 {
	speed := discoverySpeed
	if r.observationProfile != nil {
		speed = r.observationProfile.WalkSpeed
	}
	if r.doorwayCorridor != nil && r.doorwaySequence == r.commandSequence && r.intentActive {
		speed = min(speed, .12)
	}
	return speed
}
func (r *SiteRobot) turningSpeed() float64 {
	if r.observationProfile != nil {
		return r.observationProfile.TurnSpeed
	}
	return lookSpeed
}
func (r *SiteRobot) lookTimeBudget() time.Duration {
	if r.observationProfile != nil {
		return max(8*time.Second, time.Duration((3*lookAngle/r.turningSpeed()+2)*float64(time.Second)))
	}
	return 8 * time.Second
}
func (r *SiteRobot) discoveryTimeBudget() time.Duration {
	if r.observationProfile != nil {
		return max(12*time.Second, time.Duration((2*(math.Pi/2/r.turningSpeed()+.6/r.walkingSpeed())+4)*float64(time.Second)))
	}
	return 12 * time.Second
}
