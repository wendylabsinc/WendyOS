package twinrobot

import (
	"math"
	"time"
)

// LookDiagnostics retains the measured stop cause. It never changes the turn's
// clearance, drift limit or motion authority.
type LookDiagnostics struct {
	CapturedUnixNanos int64   `json:"captured_unix_nanos"`
	RecordedUnixNanos int64   `json:"recorded_unix_nanos"`
	Epoch             uint64  `json:"epoch"`
	CommandSequence   uint64  `json:"command_sequence"`
	TranslationMetres float64 `json:"translation_m"`
	ProgressRadians   float64 `json:"progress_rad"`
	TargetRadians     float64 `json:"target_rad"`
	GuardReason       string  `json:"guard_reason"`
	DriftStop         bool    `json:"drift_stop,omitempty"`
}

func (r *SiteRobot) captureLookDiagnosticsLocked(now time.Time, reason string) {
	turn := r.lookTurn
	if turn == nil {
		return
	}
	pose := r.observed.Pose
	r.lookDiagnostics = &LookDiagnostics{
		CapturedUnixNanos: pose.Captured.UnixNano(), RecordedUnixNanos: now.UnixNano(),
		Epoch: turn.epoch, CommandSequence: r.commandSequence,
		TranslationMetres: pose.Position.Distance(turn.origin),
		ProgressRadians:   math.Remainder(pose.Yaw-turn.startYaw, 2*math.Pi) * turn.direction,
		TargetRadians:     math.Abs(turn.targetYaw - turn.startYaw), GuardReason: reason,
		DriftStop: turn.driftStop,
	}
}
