package twinrobot

import (
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	"math"
	"time"
)

// MeasuredDegrees is the last observed displacement from the starting yaw,
// signed left positive. A newer pose in the same epoch is required.
type SearchTurnMeasurement struct {
	Kind             string                  `json:"kind"`
	RequestedDegrees float64                 `json:"requestedDegrees"`
	Rate             float64                 `json:"commandedRadPerSecond"`
	MeasuredDegrees  *float64                `json:"measuredDegrees,omitempty"`
	MoveCommands     int                     `json:"acknowledgedMoveCommands"`
	PoseCaptured     time.Time               `json:"poseCaptured"`
	StopReason       string                  `json:"stopReason,omitempty"`
	Blocker          *sitenav.ClearanceCells `json:"clearanceBlocker,omitempty"`
	start            sitenav.Pose
	epoch            uint64
}

func (o *LocalizationSearchOwner) beginTurn(kind string, pose sitenav.Pose, target, rate float64) *SearchTurnMeasurement {
	m := &SearchTurnMeasurement{Kind: kind, RequestedDegrees: math.Remainder(target-pose.Yaw, 2*math.Pi) * 180 / math.Pi, Rate: rate, start: pose, PoseCaptured: pose.Captured, epoch: o.epoch}
	o.turns = append(o.turns, m)
	return m
}

func (r *SiteRobot) turnMeasurement() *SearchTurnMeasurement {
	if r.lookTurn != nil {
		return r.lookTurn.measurement
	}
	if r.discoveryMove != nil {
		return r.discoveryMove.measurement
	}
	return nil
}

func (m *SearchTurnMeasurement) observe(r *SiteRobot) {
	p := r.observed.Pose
	if r.poseEpoch == m.epoch && p.Captured.After(m.PoseCaptured) {
		degrees := math.Remainder(p.Yaw-m.start.Yaw, 2*math.Pi) * 180 / math.Pi
		m.MeasuredDegrees, m.PoseCaptured = &degrees, p.Captured
	}
}

func (o *LocalizationSearchOwner) TurnMeasurements() []SearchTurnMeasurement {
	r := o.robot
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]SearchTurnMeasurement, 0, len(o.turns))
	for _, m := range o.turns {
		if m.StopReason == "" && r.turnMeasurement() == m {
			m.observe(r)
		}
		out = append(out, *m)
	}
	return out
}

func (o *LocalizationSearchOwner) retryLookSide(p sitenav.Pose) int {
	if len(o.turns) == 0 {
		return 0
	}
	last := o.turns[len(o.turns)-1]
	if last.Kind != "look" || last.Blocker == nil || last.start.Position.Distance(p.Position) > .08 {
		return 0
	}
	return -int(math.Copysign(1, last.Rate))
}
