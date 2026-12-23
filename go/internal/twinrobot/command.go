package twinrobot

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// Command is a finite operator goal, never a velocity or an LLM control loop.
// Turning reuses the measured 60-degree controller, with a stop between steps.
type Command struct {
	Doorway bool `json:"-"`
	// Attended task queues bind every step to the original owner and odometry.
	// These are in-process preconditions, never client-supplied authority.
	ExpectedCommandSequence *uint64 `json:"-"`
	ExpectedOdometryEpoch   *uint64 `json:"-"`
	Action                  string  `json:"action"`
	DistanceMeters          float64 `json:"distance_meters,omitempty"`
	Degrees                 int     `json:"degrees,omitempty"`
	Frame                   string  `json:"frame,omitempty"`
	X                       float64 `json:"x,omitempty"`
	Z                       float64 `json:"z,omitempty"`
	// Object evidence is server-owned and cannot be injected through JSON.
	ObjectView         *ObjectView `json:"-"`
	ObjectBox          [4]float64  `json:"-"`
	MeasuredFloor      bool        `json:"-"` // Camera-recognized destination in the current map.
	LocalizeOnFloorGap bool        `json:"-"`
}

// IsWalkAction identifies bounded translations in the robot's body frame.
func IsWalkAction(action string) bool {
	switch action {
	case "forward", "backward", "left", "right":
		return true
	}
	return false
}

// ValidManualStep deliberately excludes routes, localization, task steps and
// implicit recovery. Each keyboard order can start just one finite movement.
func (q Command) ValidManualStep() bool {
	if IsWalkAction(q.Action) {
		return q == (Command{Action: q.Action, DistanceMeters: .25})
	}
	return q == (Command{Action: "turn", Degrees: 15}) || q == (Command{Action: "turn", Degrees: -15})
}

type LocalizationCameraProgress struct {
	ViewID  string `json:"view_id,omitempty"`
	State   string `json:"state"`
	Message string `json:"message"`
}

type CommandResult struct {
	// Available only in-process, before the rejected step's ownership expires.
	BeginFloorGapLocalization func(context.Context) (*LocalizationSearchOwner, error) `json:"-"`

	LocalizationState  string                      `json:"localization_state,omitempty"`
	BlockedStep        string                      `json:"blocked_step,omitempty"`
	LocalizationCamera *LocalizationCameraProgress `json:"localization_camera,omitempty"`
	ObjectSearch       *ObjectSearchProgress       `json:"object_search,omitempty"`
	State              string                      `json:"state"`
	Message            string                      `json:"message"`
	Snapshot           SiteRobotSnapshot           `json:"snapshot"`
}

var errChatLocalizationBusy = errors.New("Localization deferred while a chat movement is active. Stop the robot first to change its alignment.")

func (r *SiteRobot) CommandActive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.intentActive
}

// ExecuteCommand shares the existing controller and does not consume desktop
// sequence numbers. New explicit desktop orders supersede it; passive matching
// and unchanged settings do not take ownership. Cancellation stops
// this goal, but never sends a late stop over a newer operator's goal.
func (r *SiteRobot) ExecuteCommand(ctx context.Context, q Command) CommandResult {
	result := func(state, message string) CommandResult {
		return CommandResult{State: state, Message: message, Snapshot: r.Status()}
	}
	walking := IsWalkAction(q.Action)
	if q.Action != "stop" && q.Action != "turn" && q.Action != "navigate" && !walking && q.Action != "approach_object" {
		return result("rejected", "Unknown robot command.")
	}
	if q.Action == "turn" && (q.Degrees == 0 || q.Degrees < -180 || q.Degrees > 180) {
		return result("rejected", "Turn by 1 to 180 degrees; positive is left, negative is right.")
	}
	if walking && !validWalkDistance(q.DistanceMeters) {
		if q.Action == "backward" {
			return result("rejected", "Backward distance must be 0.1 to 2 meters.")
		}
		if q.Action == "forward" {
			return result("rejected", "Forward distance must be 0.1 to 2 meters.")
		}
		return result("rejected", "Sidestep distance must be 0.1 to 2 meters.")
	}
	if q.Action == "navigate" && (q.Frame == "" || math.IsNaN(q.X) || math.IsInf(q.X, 0) || math.IsNaN(q.Z) || math.IsInf(q.Z, 0)) {
		return result("rejected", "A saved destination in the current map is required.")
	}
	strictMeasuredFloor := q.Action == "approach_object" || q.MeasuredFloor
	r.mu.Lock()
	if q.Action == "stop" {
		r.intentGeneration++
		r.intentActive = false
		r.motionRecoveryAllowed = false
		r.message = "Stopped"
		err := r.stopLocked()
		r.mu.Unlock()
		if err != nil {
			return result("failed", err.Error())
		}
		return result("completed", "Stop acknowledged.")
	}
	if (q.ExpectedCommandSequence != nil && *q.ExpectedCommandSequence != r.commandSequence) ||
		(q.ExpectedOdometryEpoch != nil && *q.ExpectedOdometryEpoch != r.poseEpoch) {
		r.mu.Unlock()
		return result("superseded", "Robot ownership or odometry changed before this task could start.")
	}
	if ctx.Err() != nil || r.intentActive || r.moving || r.stopUnconfirmed || r.closed || r.ctx.Err() != nil {
		r.mu.Unlock()
		return result("rejected", "Robot is busy, stopped without acknowledgement, disconnected, or the request was canceled.")
	}
	if r.manualGuard != nil {
		if !q.ValidManualStep() {
			r.mu.Unlock()
			return result("rejected", "Manual observation supports individual steps and turns only.")
		}
		if err := r.manualGuard(); err != nil {
			r.mu.Unlock()
			return result("rejected", err.Error())
		}
	}
	if q.Action == "approach_object" {
		// Revalidate evidence while atomically acquiring command ownership. A
		// manual order or a new chat goal cannot race a checked object target.
		target, err := r.locateObjectViewLocked(q.ObjectView, q.ObjectBox)
		if err != nil {
			r.mu.Unlock()
			return result("rejected", err.Error())
		}
		q.Action, q.Frame, q.X, q.Z = "navigate", target.Frame, target.ApproachX, target.ApproachZ
	}
	r.intentGeneration++
	generation, sequence := r.intentGeneration, r.commandSequence
	r.intentActive = true
	if q.Doorway {
		goal := r.alignment.ToRobot(sitenav.Point{X: q.X, Y: -q.Z})
		if q.Action != "navigate" || q.Frame != r.frame || math.Hypot(goal.X-r.observed.Pose.Position.X, goal.Y-r.observed.Pose.Position.Y) < .8 || math.Hypot(goal.X-r.observed.Pose.Position.X, goal.Y-r.observed.Pose.Position.Y) > 2.4 {
			r.intentActive = false
			r.mu.Unlock()
			return result("rejected", "A doorway crossing must span 0.8 to 2.4 metres from its line-up point.")
		}
		r.doorwayCorridor = &sitenav.Corridor{From: r.observed.Pose.Position, To: goal, HalfWidth: .45}
		r.doorwaySequence = sequence
	} else {
		r.doorwayCorridor = nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.intentGeneration == generation {
			r.intentActive = false
			r.doorwayCorridor = nil
		}
	}()

	steps, direction, remaining := 1, 1, q.Degrees
	if q.Action == "turn" {
		if remaining < 0 {
			remaining, direction = -remaining, -1
		}
		steps = (remaining + 59) / 60
	}
	for step := 0; step < steps; step++ {
		// Start the first step under the same lock as evidence validation.
		if step > 0 {
			r.mu.Lock()
		}
		if r.intentGeneration != generation || r.commandSequence != sequence {
			r.mu.Unlock()
			return result("superseded", "A newer operator command replaced this goal.")
		}
		if ctx.Err() != nil {
			err := r.stopLocked()
			r.mu.Unlock()
			return result("canceled", errors.Join(ctx.Err(), err).Error())
		}
		r.heartbeat = time.Now()
		var err error
		if q.Action == "turn" {
			angle := min(remaining, 60)
			err = r.startLookLocked(direction, float64(angle)*math.Pi/180, lookSpeed, nil, false)
			remaining -= angle
		} else if walking {
			err = r.walkStraightLocked(q.Action, q.DistanceMeters)
		} else if q.Frame == "" {
			// Only a validated object view can supply a local navigation goal.
			err = r.planRouteLocked(sitenav.Alignment{}, sitenav.Point{X: q.X, Y: -q.Z}, true, true, nil)
		} else {
			err = r.destinationWithPolicyLocked(q.Frame, q.X, q.Z, true, strictMeasuredFloor)
		}
		if walking && q.LocalizeOnFloorGap && errors.As(err, new(walkFloorGap)) {
			expires, _ := ctx.Deadline()
			step := driveStepOwner{generation: generation, sequence: sequence, epoch: r.poseEpoch, expires: expires}
			r.mu.Unlock()
			blocked := result("rejected", err.Error())
			blocked.BeginFloorGapLocalization = func(ctx context.Context) (*LocalizationSearchOwner, error) {
				return r.beginSearch(ctx, true, &step)
			}
			return blocked
		}
		r.mu.Unlock()
		if err != nil {
			return result("rejected", err.Error())
		}
		for {
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
			r.mu.Lock()
			if r.intentGeneration != generation || r.commandSequence != sequence {
				r.mu.Unlock()
				return result("superseded", "A newer operator command replaced this goal.")
			}
			if ctx.Err() != nil {
				err := r.stopLocked()
				r.mu.Unlock()
				return result("canceled", errors.Join(ctx.Err(), err).Error())
			}
			r.heartbeat = time.Now()
			moving, message := r.moving, r.message
			success := !r.stopUnconfirmed && !r.closed && r.ctx.Err() == nil &&
				((q.Action == "turn" && r.lookState == 2) || (q.Action == "navigate" && message == "Arrived") || (walking && r.discoveryState == 2))
			r.mu.Unlock()
			if !moving {
				if !success {
					return result("failed", message)
				}
				break
			}
		}
	}
	return result("completed", "Goal completed and Stop acknowledged.")
}
