package twinrobot

import (
	"math"
	"time"
)

// DiscoveryDiagnostics is an observation of the controller's current leg. It
// never supplies a control input, changes a guard or grants motion authority.
type DiscoveryDiagnostics struct {
	CapturedUnixNanos   int64                    `json:"captured_unix_nanos"`
	RecordedUnixNanos   int64                    `json:"recorded_unix_nanos"`
	Epoch               uint64                   `json:"epoch"`
	Origin              DiscoveryDiagnosticPoint `json:"origin"`
	Target              DiscoveryDiagnosticPoint `json:"target"`
	LegYaw              float64                  `json:"leg_yaw"`
	CurrentPose         DiscoveryDiagnosticPose  `json:"current_pose"`
	ProgressMetres      float64                  `json:"progress_m"`
	LateralMetres       float64                  `json:"lateral_m"`
	SignedLateralMetres float64                  `json:"signed_lateral_m"`
	HeadingErrorRadians float64                  `json:"heading_error_rad"`
	Phase               string                   `json:"phase"`
	GuardReason         string                   `json:"guard_reason,omitempty"`
	DriftStop           bool                     `json:"drift_stop,omitempty"`
	CommandSequence     uint64                   `json:"command_sequence"`
}

type DiscoveryDiagnosticPoint struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

type DiscoveryDiagnosticPose struct {
	X   float64 `json:"x"`
	Y   float64 `json:"y"`
	Yaw float64 `json:"yaw"`
}

func (r *SiteRobot) captureDiscoveryDiagnosticsLocked(now time.Time, reason string) {
	move := r.discoveryMove
	if move == nil {
		return
	}
	p := r.observed.Pose
	dx, dy := p.Position.X-move.origin.X, p.Position.Y-move.origin.Y
	travelYaw := move.yaw + float64(move.sidestep)*math.Pi/2
	progress := dx*math.Cos(travelYaw) + dy*math.Sin(travelYaw)
	if discoveryMoveSpeed(move) < 0 {
		progress = -progress
	}
	lateral := -dx*math.Sin(travelYaw) + dy*math.Cos(travelYaw)
	phase := "advancing"
	if move.turning {
		phase = "turning"
	}
	if move.waitingAtBend || move.settlingSidestep {
		phase = "settling"
	}
	if reason != "" {
		phase = "stopped"
	}
	r.discoveryDiagnostics = &DiscoveryDiagnostics{
		CapturedUnixNanos: p.Captured.UnixNano(), RecordedUnixNanos: now.UnixNano(), Epoch: r.poseEpoch,
		Origin: DiscoveryDiagnosticPoint{move.origin.X, move.origin.Y}, Target: DiscoveryDiagnosticPoint{move.target.X, move.target.Y},
		LegYaw: move.yaw, CurrentPose: DiscoveryDiagnosticPose{p.Position.X, p.Position.Y, p.Yaw},
		ProgressMetres: progress, LateralMetres: math.Abs(lateral), SignedLateralMetres: lateral,
		HeadingErrorRadians: math.Abs(math.Remainder(p.Yaw-move.yaw, 2*math.Pi)), Phase: phase, GuardReason: reason,
		DriftStop: move.driftStop && reason != "", CommandSequence: r.commandSequence,
	}
}
