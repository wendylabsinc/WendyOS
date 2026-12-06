package twinrobot

import (
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

type ViewpointCandidate struct {
	TurnDegrees int     `json:"turnDegrees"`
	Distance    float64 `json:"distanceMetres,omitempty"`
	Outcome     string  `json:"outcome"`
	sitenav.ClearanceCells
}

type ViewpointDecision struct {
	ScanReceived time.Time              `json:"scanReceived"`
	ScanCaptured float64                `json:"scanCaptured"`
	Pose         sitenav.Pose           `json:"odometry"`
	FloorHeight  float64                `json:"floorHeightMetres"`
	Grid         *sitenav.ViewpointGrid `json:"grid,omitempty"`
	Evaluated    []ViewpointCandidate   `json:"evaluated,omitempty"`
	Error        string                 `json:"error,omitempty"`
}

func (d *ViewpointDecision) candidate(angle, distance float64, reason string, cells sitenav.ClearanceCells) {
	if d != nil {
		d.Evaluated = append(d.Evaluated, ViewpointCandidate{int(math.Round(angle * 180 / math.Pi)), distance, reason, cells})
	}
}
