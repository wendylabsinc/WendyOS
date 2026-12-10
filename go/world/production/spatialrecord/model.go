// Package spatialrecord validates source-attested spatial observations. It does
// not establish the accuracy of an estimate, modify a map, or authorize motion.
package spatialrecord

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/world/internal/world"
	"github.com/wendylabsinc/wendy/go/world/production/jws"
	"github.com/wendylabsinc/wendy/go/world/production/serviceorigin"
	"github.com/wendylabsinc/wendy/go/world/production/trustedtime"
)

const (
	ComponentType     = "wendy.spatial.observation.v1"
	AppVersion        = "wendy-spatial-observation-v1"
	Version           = 1
	MaxBytes          = 16 << 10
	MaxEvidence       = 8
	EstimateLifetime  = 5 * time.Second
	RevisionLifetime  = 60 * time.Second
	ConfidenceMeaning = "source-reported fit quality; not calibrated probability"
	Axes              = "ENU: x east, y north, z up"
)

var ErrInvalid = errors.New("invalid source-attested spatial observation")

type Evidence struct {
	RecordID  string `json:"record_id"`
	SHA256    string `json:"sha256"`
	MediaType string `json:"media_type"`
	Size      int64  `json:"size"`
}

type Revision struct {
	ParentSHA256 string `json:"parent_sha256"`
	SHA256       string `json:"sha256"`
	Status       string `json:"status"`
}

// Evidence is an immutable reference. This metadata path never transfers media
// bytes or asserts the receiver has fetched or independently interpreted them.
// A map revision is a proposal under the publisher's source key, not permission
// to overwrite another robot's accepted blueprint.
type Observation struct {
	Version                int            `json:"version"`
	Kind                   string         `json:"kind"`
	RobotID                string         `json:"robot_id"`
	RunID                  string         `json:"run_id"`
	SimulationEpoch        uint64         `json:"simulation_epoch"`
	SimulationNS           int64          `json:"simulation_ns"`
	SimulationAnchorUnixNS int64          `json:"simulation_anchor_unix_ns"`
	CapturedUnixNS         int64          `json:"captured_unix_ns"`
	Frame                  world.FrameRef `json:"frame"`
	Axes                   string         `json:"axes"`
	BlueprintSHA256        string         `json:"blueprint_sha256"`
	Method                 string         `json:"method"`
	ConfidenceMeaning      string         `json:"confidence_meaning"`
	Quality                float64        `json:"quality"`
	PositionM              []float64      `json:"position_m,omitempty"`
	QuaternionWXYZ         []float64      `json:"quaternion_wxyz,omitempty"`
	// Row-major covariance: pose [x,y,z,rx,ry,rz] in metres/radians with
	// infinitesimal rotations in world ENU axes; sighting [x,y,z] in metres.
	Covariance  []float64  `json:"covariance,omitempty"`
	Evidence    []Evidence `json:"evidence"`
	MapRevision *Revision  `json:"map_revision,omitempty"`
}

func bounded(s string, max int) bool {
	return strings.TrimSpace(s) == s && len(s) > 0 && len(s) <= max && !strings.ContainsAny(s, "\x00\r\n")
}
func digest(s string) bool {
	b, e := hex.DecodeString(s)
	return e == nil && len(b) == 32 && len(s) == 64 && strings.ToLower(s) == s
}
func finite(v float64) bool         { return !math.IsNaN(v) && !math.IsInf(v, 0) }
func ClockDomain(run string) string { return "simulation:" + run }
func (o Observation) Lifetime() time.Duration {
	if o.Kind == "map_revision" {
		return RevisionLifetime
	}
	return EstimateLifetime
}
func (o Observation) PhysicalUntil() time.Time {
	return time.Unix(0, o.CapturedUnixNS).Add(o.Lifetime())
}
func (o Observation) SampleTime() time.Time {
	return time.Unix(0, o.SimulationAnchorUnixNS+o.SimulationNS)
}

func covariance(v []float64, n int) bool {
	if len(v) != n*n {
		return false
	}
	// Strictly positive-definite covariance; unknown uncertainty cannot be encoded
	// as a zero matrix. A Cholesky factor also rejects inconsistent cross terms.
	l := make([]float64, len(v))
	for i := 0; i < n; i++ {
		for j := 0; j < n; j++ {
			if !finite(v[i*n+j]) || math.Abs(v[i*n+j]-v[j*n+i]) > 1e-8 {
				return false
			}
		}
		if v[i*n+i] <= 0 || v[i*n+i] > 1e4 {
			return false
		}
		for j := 0; j <= i; j++ {
			sum := v[i*n+j]
			for k := 0; k < j; k++ {
				sum -= l[i*n+k] * l[j*n+k]
			}
			if i == j {
				if sum <= 1e-12 {
					return false
				}
				l[i*n+j] = math.Sqrt(sum)
			} else {
				l[i*n+j] = sum / l[j*n+j]
			}
		}
	}
	return true
}

func (o Observation) Validate() error {
	if o.Version != Version || !bounded(o.RobotID, 128) || !bounded(o.RunID, 128) || o.SimulationEpoch == 0 || o.SimulationNS < 0 || o.SimulationAnchorUnixNS <= 0 || o.SimulationNS > math.MaxInt64-o.SimulationAnchorUnixNS || o.CapturedUnixNS <= 0 || o.Frame.Validate() != nil || !bounded(o.Frame.ID, 128) || !bounded(o.Frame.Revision, 128) || o.Axes != Axes || !digest(o.BlueprintSHA256) || !bounded(o.Method, 256) || o.ConfidenceMeaning != ConfidenceMeaning || !finite(o.Quality) || o.Quality < 0 || o.Quality > 1 || len(o.Evidence) < 1 || len(o.Evidence) > MaxEvidence {
		return ErrInvalid
	}
	seen := map[string]bool{}
	for _, e := range o.Evidence {
		if !bounded(e.RecordID, 256) || seen[e.RecordID] || !digest(e.SHA256) || !bounded(e.MediaType, 128) || e.Size <= 0 || e.Size > 8<<20 {
			return ErrInvalid
		}
		seen[e.RecordID] = true
	}
	switch o.Kind {
	case "pose", "sighting":
		if len(o.PositionM) != 3 || o.MapRevision != nil {
			return ErrInvalid
		}
		for _, v := range o.PositionM {
			if !finite(v) || math.Abs(v) > 1e6 {
				return ErrInvalid
			}
		}
		if o.Kind == "pose" {
			if len(o.QuaternionWXYZ) != 4 || !covariance(o.Covariance, 6) {
				return ErrInvalid
			}
			norm := 0.
			for _, v := range o.QuaternionWXYZ {
				if !finite(v) {
					return ErrInvalid
				}
				norm += v * v
			}
			if math.Abs(norm-1) > 1e-5 {
				return ErrInvalid
			}
		} else if len(o.QuaternionWXYZ) != 0 || !covariance(o.Covariance, 3) {
			return ErrInvalid
		}
	case "map_revision":
		r := o.MapRevision
		if r == nil || !digest(r.ParentSHA256) || !digest(r.SHA256) || r.ParentSHA256 != o.BlueprintSHA256 || r.ParentSHA256 == r.SHA256 || r.Status != "proposed" || len(o.PositionM) != 0 || len(o.QuaternionWXYZ) != 0 || len(o.Covariance) != 0 {
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	return nil
}

func Encode(o Observation) ([]byte, error) {
	if e := o.Validate(); e != nil {
		return nil, e
	}
	b, e := json.Marshal(o)
	if len(b) > MaxBytes {
		return nil, ErrInvalid
	}
	return b, e
}
func Decode(raw []byte) (Observation, error) {
	var o Observation
	if len(raw) == 0 || len(raw) > MaxBytes || jws.DecodeStrict(raw, &o) != nil {
		return o, ErrInvalid
	}
	return o, o.Validate()
}

// ValidatePublication binds the original sensor clock, frame and input lineage
// to the signed publication. Authentication/current source authority remain the
// host's responsibility. The host admits this schema only in simulation.
func ValidatePublication(p serviceorigin.PublishRequest) (Observation, time.Time, error) {
	o, e := Decode(p.Payload)
	if e != nil || p.Entity != o.RobotID+"/"+o.Kind || p.ComponentType != ComponentType || p.Tombstone || p.Frame != o.Frame || p.Timing.Validate() != nil || p.Timing.ClockDomain != ClockDomain(o.RunID) || !p.Timing.ErrorKnown || p.Timing.ErrorBound > 250*time.Millisecond || !p.Timing.SampleTime.Equal(o.SampleTime()) || p.TTL <= 0 || p.TTL > o.Lifetime() || max(p.Timing.ErrorBound, p.Timing.AgeHint) >= p.TTL || p.Provenance.Validate() != nil || p.Provenance.Origin != world.Inferred || p.Provenance.AppVersion != AppVersion || p.Provenance.ModelID != o.Method || len(p.Provenance.Inputs) != len(o.Evidence) {
		return Observation{}, time.Time{}, ErrInvalid
	}
	for i, in := range p.Provenance.Inputs {
		if in.ID != o.Evidence[i].RecordID || in.Origin != world.Simulated || in.Simulation == nil || in.Simulation.RunID != o.RunID || in.Simulation.ClockDomain != p.Timing.ClockDomain {
			return Observation{}, time.Time{}, ErrInvalid
		}
	}
	// Shorter caller TTL is also a cap on the original physical capture, not a
	// fresh lease at signing, forwarding, reconnect or receiver restart.
	return o, time.Unix(0, o.CapturedUnixNS).Add(p.TTL - p.Timing.ErrorBound), nil
}

func PhysicalCurrent(o Observation, interval trustedtime.Interval) error {
	if o.Validate() != nil || interval.Validate() != nil || time.Unix(0, o.CapturedUnixNS).After(interval.Latest) || !interval.Latest.Before(o.PhysicalUntil()) {
		return ErrInvalid
	}
	return nil
}
