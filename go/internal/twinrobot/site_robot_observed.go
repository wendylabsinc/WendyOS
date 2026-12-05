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
// transport. Physical Go2 sessions retain their existing defaults. Lower
// command rates do not reduce the standard stopping and clearance envelopes.
type ObservationRobotProfile struct {
	sitenav.BodyEnvelope
	WalkSpeed float64 `json:"walk_speed"`
	TurnSpeed float64 `json:"turn_speed"`
	MinHeight float64 `json:"min_height"`
	MaxHeight float64 `json:"max_height"`
}

func (p ObservationRobotProfile) validate() error {
	finite := func(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
	if !p.BodyEnvelope.Valid() || !finite(p.WalkSpeed) || !finite(p.TurnSpeed) ||
		p.WalkSpeed <= 0 || p.WalkSpeed > sitenav.WalkingSpeed || p.TurnSpeed <= 0 || p.TurnSpeed > sitenav.TurningSpeed ||
		!finite(p.MinHeight) || !finite(p.MaxHeight) || p.MinHeight <= 0 || p.MaxHeight <= p.MinHeight || p.MaxHeight > p.Height {
		return errors.New("Invalid robot observation or motion profile.")
	}
	return nil
}

type ObservationMotionCommand struct {
	Kind              string  `json:"kind"`
	Forward           float64 `json:"forward"`
	Yaw               float64 `json:"yaw"`
	LeaseMilliseconds int     `json:"lease_ms"`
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
	r.commandTransport = func(ctx context.Context, kind pb.UnitreeCommand, forward, yaw float64) error {
		c := ObservationMotionCommand{Forward: forward, Yaw: yaw, LeaseMilliseconds: 500}
		switch kind {
		case pb.UnitreeCommand_UNITREE_COMMAND_MOVE:
			c.Kind = "move"
		case pb.UnitreeCommand_UNITREE_COMMAND_STOP:
			c.Kind = "stop"
		default:
			return errors.New("Command unsupported by observation transport.")
		}
		return command(ctx, c)
	}
	go r.run()
	return r, nil
}

// ReceiveObservation never renews operator authority. Invalid posture or a
// continuity break invalidates localization and stops the standard controller.
func (r *SiteRobot) ReceiveObservation(pose sitenav.Pose, up float64, points []sitenav.Vertex) error {
	r.mu.Lock()
	defer r.mu.Unlock()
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
	err := r.observed.ReceiveCloud(points, pose.Captured, pose.Received, now, .05)
	if err == nil {
		err = r.observed.Ready(now)
	}
	if err != nil {
		r.message = err.Error()
		if r.moving {
			r.stopForObservationLossLocked()
		}
		return err
	}
	if !r.moving && !r.stopUnconfirmed && r.motionFailure == "" {
		r.message = "Live LiDAR and odometry."
	}
	return nil
}

func (r *SiteRobot) walkingSpeed() float64 {
	if r.observationProfile != nil {
		return r.observationProfile.WalkSpeed
	}
	return discoverySpeed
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
