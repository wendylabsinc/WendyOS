// Package robotspatial reads commissioned robot poses from the standard World
// app API. A position is a source-attested estimate, never motion authority.
package robotspatial

import (
	"errors"
	"time"

	"github.com/wendylabsinc/wendy/go/world/internal/world"
	"github.com/wendylabsinc/wendy/go/world/production/internal/derivedreader"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
)

var (
	ErrRefused     = errors.New("robot position query refused")
	ErrUnavailable = errors.New("current comparable robot position unavailable")
)

type Source = derivedreader.Source
type Frame = world.FrameRef
type Clock = derivedreader.Clock

// CommissionedRobot binds a friendly robot identifier to an exact signed
// service source. Payload identifiers alone never establish robot identity.
type CommissionedRobot struct {
	RobotID string `json:"robot_id"`
	Source  Source `json:"source"`
}

type Config struct {
	Tenant                 string              `json:"tenant"`
	Site                   string              `json:"site"`
	Device                 string              `json:"device"`
	App                    string              `json:"app"`
	Service                string              `json:"service"`
	ExpectedGeneration     uint64              `json:"expected_generation,omitempty"`
	RootsDER               [][]byte            `json:"roots_der"`
	RunID                  string              `json:"run_id"`
	SimulationEpoch        uint64              `json:"simulation_epoch"`
	SimulationAnchorUnixNS int64               `json:"simulation_anchor_unix_ns"`
	Frame                  Frame               `json:"frame"`
	BlueprintSHA256        string              `json:"blueprint_sha256"`
	Robots                 []CommissionedRobot `json:"robots"`
	RequestTimeoutMS       int64               `json:"request_timeout_ms,omitempty"`
	ClockMaxWidthMS        int64               `json:"clock_max_width_ms,omitempty"`
	MaxPairSkewMS          int64               `json:"max_pair_skew_ms,omitempty"`
}

type Position struct {
	RobotID            string                    `json:"robot_id"`
	Source             Source                    `json:"source"`
	Observation        spatialrecord.Observation `json:"observation"`
	EnvelopeJSON       []byte                    `json:"envelope_json"`
	EnvelopeSHA256     string                    `json:"envelope_sha256"`
	RecordSHA256       string                    `json:"record_sha256"`
	Version            world.Version             `json:"version"`
	SampleValidUntil   time.Time                 `json:"sample_valid_until"`
	PhysicalValidUntil time.Time                 `json:"physical_valid_until"`
	TimingErrorBound   time.Duration             `json:"timing_error_bound_ns"`
}

type Unavailable struct {
	RobotID string `json:"robot_id"`
	Reason  string `json:"reason"`
}

type Snapshot struct {
	Status      string        `json:"status"`
	Clock       Clock         `json:"clock"`
	Positions   []Position    `json:"positions"`
	Unavailable []Unavailable `json:"unavailable"`
}

// RelativePose describes two observed samples, with no motion extrapolation.
// Covariance is an upper bound under unknown cross-correlation, assuming the
// source covariances are valid. It is not a calibrated probability or clearance.
type RelativePose struct {
	DeltaENU                [3]float64 `json:"delta_enu_m"`
	QuaternionWXYZ          [4]float64 `json:"quaternion_wxyz"`
	DistanceM               float64    `json:"distance_m"`
	PositionCovariance      [9]float64 `json:"position_covariance_m2"`
	DistanceVarianceBoundM2 *float64   `json:"distance_variance_bound_m2,omitempty"`
	SampleSkewNS            int64      `json:"sample_skew_ns"`
	CovarianceMeaning       string     `json:"covariance_meaning"`
}

type Pair struct {
	Requester Position     `json:"requester"`
	Helper    Position     `json:"helper"`
	Relative  RelativePose `json:"relative"`
	Clock     Clock        `json:"clock"`
}

type Neighbor struct {
	Position Position     `json:"position"`
	Relative RelativePose `json:"relative"`
}

type NearbyResult struct {
	Reference   Position      `json:"reference"`
	Neighbors   []Neighbor    `json:"neighbors"`
	Unavailable []Unavailable `json:"unavailable"`
	Clock       Clock         `json:"clock"`
}
