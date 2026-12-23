package twinrobot

import (
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// SearchReadiness reports current measured clearance, not motion authority or
// future controller performance. Reading it never matches the room, renews an
// operator lease, changes a motion order, or sends a command.
type SearchReadiness struct {
	MatchingReady          bool    `json:"matching_ready"`
	MatchingReason         string  `json:"matching_reason"`
	MeasurementsReady      bool    `json:"measurements_ready"`
	Turn                   bool    `json:"turn"`
	FullScan               bool    `json:"full_scan"`
	TurnDirection          int     `json:"turn_direction"`
	Discovery              bool    `json:"discovery"`
	DiscoveryTurnRequired  bool    `json:"discovery_turn_required"`
	DiscoveryDistance      float64 `json:"discovery_distance"`
	Reason                 string  `json:"reason"`
	TurnReason             string  `json:"turn_reason"`
	DiscoveryReason        string  `json:"discovery_reason"`
	PoseCapturedUnixNanos  int64   `json:"pose_captured_unix_nanos"`
	CloudCapturedUnixNanos int64   `json:"cloud_captured_unix_nanos"`
}

func (r *SiteRobot) SearchReadiness() SearchReadiness {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := SearchReadiness{}
	if r.closed || r.ctx.Err() != nil {
		result.Reason = "Robot observation transport is closed."
		return result
	}
	if r.moving || r.stopUnconfirmed {
		result.Reason = "Wait for an acknowledged Stop before checking the start position."
		return result
	}
	now := time.Now()
	if !r.observed.CloudAt.IsZero() {
		result.CloudCapturedUnixNanos = r.observed.CloudAt.UnixNano()
	}
	// Matching may use measured structural surfaces even when surrounding
	// floor does not permit motion. Keep the existing navigation checks below
	// independent; this flag neither clears a path nor acquires authority.
	if err := r.observed.SurfaceReady(now); err != nil {
		result.MatchingReason = err.Error()
	} else {
		result.MatchingReady = true
		result.PoseCapturedUnixNanos = r.observed.Pose.Captured.UnixNano()
	}
	if err := r.observed.Ready(now); err != nil {
		result.Reason = err.Error()
		return result
	}
	result.MeasurementsReady = true
	pose := r.observed.Pose
	result.PoseCapturedUnixNanos = pose.Captured.UnixNano()
	var departure *sitenav.Departure
	if r.underBodyAllowance {
		departure = &sitenav.Departure{Position: pose.Position, Yaw: pose.Yaw}
	}
	// Match Look's direction selection and stopping sweep. A complete scan
	// additionally requires every subsequent standard 60-degree step to fit
	// in the currently observed grid, without assuming later floor returns.
	turnGrid := r.navigationGridLocked(departure)
	stopAngle := lookStopMargin
	if r.observationProfile != nil {
		stopAngle = turnClearanceAngle(r.effectiveLookSpeed(searchTurnSpeed))
	}
	direction := 1
	if !turnGrid.Turn(pose.Position, pose.Yaw, pose.Yaw+lookAngle+stopAngle) {
		direction = -1
	}
	result.Turn = turnGrid.Turn(pose.Position, pose.Yaw, pose.Yaw+float64(direction)*(lookAngle+stopAngle))
	if result.Turn {
		result.TurnDirection = direction
		result.FullScan = true
		for i := 1; i < LocalizationTurnCount; i++ {
			yaw := pose.Yaw + float64(direction*i)*lookAngle
			if !turnGrid.Turn(pose.Position, yaw, yaw+float64(direction)*(lookAngle+stopAngle)) {
				result.FullScan = false
				break
			}
		}
	}
	if !result.Turn {
		result.TurnReason = "An obstacle, drop or unobserved floor blocks the standard look turn."
	} else if !result.FullScan {
		result.TurnReason = "Current observations do not clear every turn in a full scan."
	}
	// Use the actual discovery planner and its unchanged stopping horizon,
	// margins and viewpoint alternatives. No session history is mutated.
	history := discoveryHistory{root: 1, epoch: r.poseEpoch, visited: []sitenav.Point{pose.Position}}
	move, err := planDiscoveryView(r.observed.Grid.WithDeparture(departure), pose, history, r.turningSpeed(), nil, nil)
	if err == nil {
		result.Discovery = true
		result.DiscoveryTurnRequired = move.turning
		result.DiscoveryDistance = math.Hypot(move.target.X-pose.Position.X, move.target.Y-pose.Position.Y)
	} else {
		result.DiscoveryReason = err.Error()
	}
	if !result.Turn && !result.Discovery {
		result.Reason = result.TurnReason + " " + result.DiscoveryReason
	} else {
		result.Reason = "Current sensor observations clear the reported actions; live motion checks still apply."
	}
	return result
}
