// Package robotinteraction coordinates bounded help and item-handoff requests.
// It consumes authenticated peer poses and sensor evidence; it never drives a
// robot, authorizes a gripper, or treats arrival as a completed physical action.
package robotinteraction

import (
	"context"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/world/production/robotspatial"
)

const (
	Version            = 1
	MaxRequestBytes    = 4096
	MaxRequestLifetime = 3 * time.Minute
	EvidenceLifetime   = 2 * time.Second
	Help               = "help"
	Handoff            = "handoff"
	Offered            = "offered"
	Accepted           = "accepted"
	Approaching        = "approaching"
	Waiting            = "waiting_for_peer"
	RendezvousReady    = "rendezvous_ready"
	Acquired           = "receiver_acquired"
	Completed          = "completed"
	Rejected           = "rejected"
	Canceled           = "canceled"
	Expired            = "expired"
)

var (
	ErrRefused     = errors.New("robot interaction refused")
	ErrUnavailable = errors.New("current robot interaction evidence unavailable")
	ErrStopped     = errors.New("robot interaction generation stopped")
	ErrConflict    = errors.New("robot interaction changed or request ID reused")
)

// RobotCapabilities are commissioned host configuration. Advertisements or
// request bodies cannot grant a robot capabilities or physical authority.
type RobotCapabilities struct {
	RobotID      string   `json:"robot_id"`
	Navigate     bool     `json:"navigate"`
	HelpSkills   []string `json:"help_skills"`
	Gripper      bool     `json:"gripper"`
	MaxPayloadKG float64  `json:"max_payload_kg"`
	ReachM       float64  `json:"reach_m"`
	BodyRadiusM  float64  `json:"body_radius_m"`
}

type Request struct {
	Version       int     `json:"version"`
	ID            string  `json:"id"`
	FromID        string  `json:"from_id"`
	ToID          string  `json:"to_id"`
	Kind          string  `json:"kind"`
	HelpSkill     string  `json:"help_skill,omitempty"`
	ObjectID      string  `json:"object_id,omitempty"`
	ObjectMassKG  float64 `json:"object_mass_kg,omitempty"`
	Generation    string  `json:"generation"`
	IssuedUnixNS  int64   `json:"issued_unix_ns"`
	ExpiresUnixNS int64   `json:"expires_unix_ns"`
	MaxTravelM    float64 `json:"max_travel_m"`
	StandoffM     float64 `json:"standoff_m"`
}

func (r Request) Validate() error {
	if r.Version != Version || !bounded(r.ID) || !bounded(r.FromID) || !bounded(r.ToID) || r.FromID == r.ToID || !bounded(r.Generation) || r.IssuedUnixNS <= 0 || r.ExpiresUnixNS <= r.IssuedUnixNS || r.ExpiresUnixNS-r.IssuedUnixNS > int64(MaxRequestLifetime) || !positive(r.MaxTravelM, 1000) || !positive(r.StandoffM, 100) {
		return ErrRefused
	}
	switch r.Kind {
	case Help:
		if !bounded(r.HelpSkill) || r.ObjectID != "" || r.ObjectMassKG != 0 {
			return ErrRefused
		}
	case Handoff:
		if !bounded(r.ObjectID) || !positive(r.ObjectMassKG, 1000) || r.HelpSkill != "" {
			return ErrRefused
		}
	default:
		return ErrRefused
	}
	return nil
}

// PositionProvider must authenticate the commissioned sources and query their
// current authority on every call, as robotspatial.Session does. Validating JSON
// or an old signature alone does not satisfy this interface's trust contract.
type PositionProvider interface {
	QueryPair(context.Context, string, string) (robotspatial.Pair, error)
}

type Config struct {
	// Generation is fresh task authority, distinct from the World deployment
	// generation. Never recreate a stopped manager with the same generation.
	Generation     string
	ExpiresAt      time.Time
	Robots         []RobotCapabilities
	Positions      PositionProvider
	Clock          func(context.Context) (robotspatial.Clock, error)
	VerifyEvidence EvidenceVerifier
	MaxRequests    int // Default 128, never evicted within a generation (replay protection).
}

// Goal is a short-lived navigation suggestion, not clearance or motion
// authority. The local controller must enforce actual path/odometry and time
// budgets, collision checks and Stop. ObservedTravelM is only a lower bound
// from sampled positions; it cannot measure travel between samples.
type Goal struct {
	PositionM             [3]float64         `json:"position_m"`
	Frame                 robotspatial.Frame `json:"frame"`
	StandoffM             float64            `json:"standoff_m"`
	UncertaintyPaddingM   float64            `json:"uncertainty_padding_m"`
	RequesterRecordSHA256 string             `json:"requester_record_sha256"`
	HelperRecordSHA256    string             `json:"helper_record_sha256"`
	SampleValidUntil      time.Time          `json:"sample_valid_until"`
	PhysicalValidUntil    time.Time          `json:"physical_valid_until"`
	RemainingTravelM      float64            `json:"remaining_travel_m"`
}

type State struct {
	Request         Request      `json:"request"`
	Phase           string       `json:"phase"`
	Reason          string       `json:"reason,omitempty"`
	Goal            *Goal        `json:"goal,omitempty"`
	ObservedTravelM float64      `json:"observed_travel_m"`
	RequesterReady  bool         `json:"requester_ready"`
	HelperReady     bool         `json:"helper_ready"`
	CustodyRobotID  string       `json:"custody_robot_id,omitempty"`
	Acquisition     *EvidenceRef `json:"acquisition,omitempty"`
	Release         *EvidenceRef `json:"release,omitempty"`
}

type EvidenceRef struct {
	RecordID string `json:"record_id"`
	SHA256   string `json:"sha256"`
}

// VerifiedEvidence is resolved by a trusted local adapter from independent
// sensor records, never decoded from an A2A success boolean. The adapter must
// authenticate the exact robot/source, check present source authority and
// interpret stationary, grasp, release or help-completion evidence itself.
// A release must independently prove release, not infer it from acquisition.
type VerifiedEvidence struct {
	Ref                                      EvidenceRef
	RobotID, RequestID, Generation, ObjectID string
	Kind                                     string // ready, acquired, released, help_completed
	CapturedAt, ValidUntil                   time.Time
	Stationary                               bool
	GripperReady                             bool
	ObjectHeld                               bool
}

type EvidenceVerifier func(context.Context, string, EvidenceRef) (VerifiedEvidence, error)

func bounded(s string) bool {
	return len(s) > 0 && len(s) <= 128 && strings.TrimSpace(s) == s && !strings.ContainsAny(s, "\x00\r\n")
}
func positive(v, limit float64) bool {
	return v > 0 && v <= limit && !math.IsNaN(v) && !math.IsInf(v, 0)
}
func digest(s string) bool {
	b, e := hex.DecodeString(s)
	return e == nil && len(b) == 32 && len(s) == 64 && strings.ToLower(s) == s
}
func terminal(phase string) bool {
	return phase == Completed || phase == Rejected || phase == Canceled || phase == Expired
}
func minimum(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
