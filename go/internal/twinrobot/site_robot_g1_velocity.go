package twinrobot

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

type g1TrackingBounds struct {
	Primary float64 `json:"primary"`
	Reverse float64 `json:"reverse"`
	Cross   float64 `json:"cross"`
	Yaw     float64 `json:"yaw"`
}

type G1VelocityCandidate struct {
	Scale   float64                `json:"scale"`
	Command [3]float64             `json:"command"`
	Bounds  g1TrackingBounds       `json:"bounds"`
	Clear   bool                   `json:"clear"`
	Reverse bool                   `json:"reverse_sweep_blocked,omitempty"`
	Blocker sitenav.ClearanceCells `json:"blocker"`
}

// Retained only when every bounded candidate fails. This is measured sensor
// evidence, not the room map or privileged simulation geometry.
type G1TrackingDiagnostics struct {
	Pose                 sitenav.Pose          `json:"pose"`
	RecordedUnixNanos    int64                 `json:"recorded_unix_nanos"`
	Epoch                uint64                `json:"epoch"`
	CommandSequence      uint64                `json:"command_sequence"`
	CloudCapturedNanos   int64                 `json:"cloud_captured_unix_nanos"`
	ObservationRevision  uint64                `json:"observation_revision"`
	Body                 sitenav.BodyEnvelope  `json:"body"`
	Side                 int                   `json:"side"`
	LeaseSeconds         float64               `json:"lease_seconds"`
	Requested            [3]float64            `json:"requested"`
	Measured             [3]float64            `json:"measured_body_velocity"`
	MeasuredBounds       g1TrackingBounds      `json:"measured_interval_bounds"`
	VelocityFromNanos    int64                 `json:"velocity_from_unix_nanos"`
	VelocityToNanos      int64                 `json:"velocity_to_unix_nanos"`
	Accepted             g1TrackingBounds      `json:"accepted_bounds"`
	AcceptedAtNanos      int64                 `json:"accepted_at_unix_nanos"`
	AcceptedCaptureNanos int64                 `json:"accepted_capture_unix_nanos"`
	Candidates           []G1VelocityCandidate `json:"candidates"`
	Grid                 sitenav.ViewpointGrid `json:"grid"`
	GridRadius           float64               `json:"grid_radius_m"`
	GridClipped          bool                  `json:"grid_clipped"`
	GridOriginalVoxels   int                   `json:"grid_original_voxels"`
	SerializedLimitBytes int                   `json:"serialized_limit_bytes"`
}

func (s *g1DiscoveryTracking) bounds() g1TrackingBounds {
	return g1TrackingBounds{s.peakPrimary, s.peakReverse, s.peakCross, s.peakYaw}
}

func (s *g1DiscoveryTracking) acceptVelocity(now time.Time) {
	if s.pending == nil {
		return
	}
	s.peakPrimary, s.peakReverse, s.peakCross, s.peakYaw = s.pending.Primary, s.pending.Reverse, s.pending.Cross, s.pending.Yaw
	s.acceptedAt, s.acceptedCapture, s.pending = now, s.capture, nil
}

// Try four whole-vector scales. Every trial retains all acknowledged bounds
// and the measured body's velocity. A rejected larger command cannot increase
// the history, and a smaller request cannot erase the body's stopping room.
func (r *SiteRobot) selectG1TrackingVelocity(now time.Time, pose sitenav.Pose, move *discoveryMove, requested [3]float64) (float64, float64, float64, error) {
	move.tracking.pending = nil
	evaluation, err := r.evaluateG1TrackingVelocity(pose, move, requested)
	if err != nil {
		if len(evaluation.candidates) != 0 {
			r.recordG1TrackingFailure(now, pose, move, requested, evaluation.measured, evaluation.from, evaluation.retained, evaluation.observed, evaluation.candidates)
		}
		return 0, 0, 0, err
	}
	move.tracking.pending = &evaluation.bounds
	r.g1TrackingDiagnostics = nil
	return evaluation.command[0], evaluation.command[1], evaluation.command[2], nil
}

// Only exhausted clearance candidates may be treated as a blocked plan.
// Invalid profiles and missing or discontinuous odometry remain separate errors.
type g1ClearanceError string

func (e g1ClearanceError) Error() string { return string(e) }

type g1VelocityEvaluation struct {
	command            [3]float64
	bounds             g1TrackingBounds
	measured           [3]float64
	from               time.Time
	retained, observed g1TrackingBounds
	candidates         []G1VelocityCandidate
}

// Evaluate the same candidate set for planning and execution without committing
// a command, pending bounds, capture timestamp, or diagnostic state.
func (r *SiteRobot) evaluateG1TrackingVelocity(pose sitenav.Pose, move *discoveryMove, requested [3]float64) (evaluation g1VelocityEvaluation, err error) {
	state := &move.tracking
	if !finiteTracking(requested[0]) || !finiteTracking(requested[1]) || !finiteTracking(requested[2]) || math.Abs(requested[0]) > r.walkingSpeed() || math.Abs(requested[1]) > r.observationProfile.LateralSpeed || math.Abs(requested[2]) > r.turningSpeed() {
		return evaluation, errors.New("G1 tracking requested velocity exceeds its profile.")
	}
	base, dt, err := r.g1VelocityInterval(pose, state.capture)
	if err != nil {
		return evaluation, err
	}
	if dt <= 0 {
		return evaluation, errors.New("G1 tracking needs two distinct accepted captures to bound body velocity.")
	}
	dx, dy := (pose.Position.X-base.Position.X)/dt, (pose.Position.Y-base.Position.Y)/dt
	s, c := math.Sincos(pose.Yaw)
	measured := [3]float64{dx*c + dy*s, -dx*s + dy*c, math.Remainder(pose.Yaw-base.Yaw, 2*math.Pi) / dt}
	// An average can cancel opposite motions within the sample window. Keep
	// both signs of every accepted capture interval in the braking envelope.
	observed := r.g1MeasuredBounds(pose, base.Captured, move.sidestep)
	retained := state.bounds()
	evaluation.measured, evaluation.from = measured, base.Captured
	evaluation.retained, evaluation.observed = retained, observed
	validGeometry := true
	for _, scale := range [...]float64{1, .75, .5, .25} {
		command := [3]float64{requested[0] * scale, requested[1] * scale, requested[2] * scale}
		commandPrimary, commandCross := math.Abs(command[0]), math.Abs(command[1])
		if move.sidestep != 0 {
			commandPrimary, commandCross = commandCross, commandPrimary
		}
		bounds := g1TrackingBounds{
			Primary: max(retained.Primary, commandPrimary, observed.Primary),
			Reverse: max(retained.Reverse, observed.Reverse),
			Cross:   max(retained.Cross, commandCross, observed.Cross),
			Yaw:     max(retained.Yaw, math.Abs(command[2]), observed.Yaw),
		}
		candidate := G1VelocityCandidate{Scale: scale, Command: command, Bounds: bounds}
		validGeometry = validGeometry && g1TrackingSweepValid(pose, r.observationProfile.BodyEnvelope, bounds.Primary, bounds.Cross, bounds.Yaw, move.sidestep)
		if bounds.Reverse > 0 {
			validGeometry = validGeometry && g1TrackingSweepValid(pose, r.observationProfile.BodyEnvelope, bounds.Reverse, bounds.Cross, bounds.Yaw, move.sidestep)
		}
		candidate.Clear = g1TrackingClearance(r.observed.Grid, pose, r.observationProfile.BodyEnvelope, bounds.Primary, bounds.Cross, bounds.Yaw, move.sidestep, &candidate.Blocker)
		if candidate.Clear && bounds.Reverse > 0 {
			// Body envelopes are symmetric about the origin. A pi-rotated
			// sweep checks actual reverse travel and both cross directions.
			reversePose := pose
			reversePose.Yaw += math.Pi
			candidate.Clear = g1TrackingClearance(r.observed.Grid, reversePose, r.observationProfile.BodyEnvelope, bounds.Reverse, bounds.Cross, bounds.Yaw, move.sidestep, &candidate.Blocker)
			candidate.Reverse = !candidate.Clear
		}
		evaluation.candidates = append(evaluation.candidates, candidate)
		if candidate.Clear {
			evaluation.command, evaluation.bounds = command, bounds
			return evaluation, nil
		}
		// Nested geometry checks also reject unsupported domains (for
		// example excessive derived padding). Only actual measured blocker
		// evidence establishes a retryable clearance failure.
		validGeometry = validGeometry && (candidate.Blocker.Occupied != nil || candidate.Blocker.MissingFloor != nil)
	}
	cells := evaluation.candidates[len(evaluation.candidates)-1].Blocker
	reason := "The combined G1 correction and stopping area lacks observed clearance at every bounded speed."
	if cells.Occupied != nil {
		reason += fmt.Sprintf(" Occupied cell (%d, %d).", cells.Occupied.X, cells.Occupied.Y)
	}
	if cells.MissingFloor != nil {
		reason += fmt.Sprintf(" Missing floor cell (%d, %d).", cells.MissingFloor.X, cells.MissingFloor.Y)
	}
	if !validGeometry {
		// Preserve the execution failure and diagnostics, but do not claim
		// that unsupported sweep inputs are a retryable blocked viewpoint.
		return evaluation, errors.New(reason + cells.HeightMessage())
	}
	return evaluation, g1ClearanceError(reason + cells.HeightMessage())
}

func (r *SiteRobot) g1MeasuredBounds(pose sitenav.Pose, from time.Time, side int) g1TrackingBounds {
	var bounds g1TrackingBounds
	s, c := math.Sincos(pose.Yaw)
	for i := 1; i < len(r.poseHistory); i++ {
		a, b := r.poseHistory[i-1], r.poseHistory[i]
		if a.Captured.Before(from) {
			continue
		}
		dt := b.Captured.Sub(a.Captured).Seconds() // g1VelocityInterval validated this history
		dx, dy := (b.Position.X-a.Position.X)/dt, (b.Position.Y-a.Position.Y)/dt
		primary, cross := dx*c+dy*s, -dx*s+dy*c
		if side != 0 {
			primary, cross = cross*float64(side), primary
		}
		bounds.Primary = max(bounds.Primary, primary)
		bounds.Reverse = max(bounds.Reverse, -primary)
		bounds.Cross = max(bounds.Cross, math.Abs(cross))
		bounds.Yaw = max(bounds.Yaw, math.Abs(math.Remainder(b.Yaw-a.Yaw, 2*math.Pi)/dt))
	}
	return bounds
}

func trackingSnapshotRadius(body sitenav.BodyEnvelope, b g1TrackingBounds) float64 {
	primary := max(b.Primary, b.Reverse)
	speed := math.Hypot(primary, b.Cross)
	distance, cross := speed*(g1TrackingMoveLease.Seconds()+speed)+.05, b.Cross*(g1TrackingMoveLease.Seconds()+speed)
	theta := 0.
	if b.Yaw > 0 {
		theta = b.Yaw*g1TrackingMoveLease.Seconds() + b.Yaw*b.Yaw/2 + .05
	}
	radius := math.Hypot(body.HalfLength+sitenav.Clearance, body.HalfWidth+sitenav.Clearance)
	// Keep the older, larger corner-displacement disc for diagnostic capture.
	// It encloses the tighter rectangular body bound used by clearance checks.
	margin := discoveryMargin + (distance+radius)*math.Min(theta, 2) + .025
	return distance + cross + math.Hypot(body.HalfLength+sitenav.Clearance+margin, body.HalfWidth+sitenav.Clearance+margin) + sitenav.CellSize
}

func (r *SiteRobot) recordG1TrackingFailure(now time.Time, pose sitenav.Pose, move *discoveryMove, requested, measured [3]float64, from time.Time, accepted, observed g1TrackingBounds, candidates []G1VelocityCandidate) {
	radius := 0.
	for _, c := range candidates {
		radius = max(radius, trackingSnapshotRadius(r.observationProfile.BodyEnvelope, c.Bounds))
	}
	clipped := !finiteTracking(radius) || radius > 6
	if clipped {
		radius = 6
	}
	radius = math.Ceil(radius*10) / 10
	grid := r.observed.Grid.ViewpointSnapshot(pose.Position, radius, r.observed.Grid)
	originalVoxels := len(grid.Voxels)
	if len(grid.Voxels) > 4096 {
		grid.Voxels = grid.Voxels[:4096]
		clipped = true
	}
	diagnostic := &G1TrackingDiagnostics{
		Pose: pose, RecordedUnixNanos: now.UnixNano(), Epoch: r.poseEpoch, CommandSequence: r.commandSequence,
		CloudCapturedNanos: r.observed.CloudAt.UnixNano(), ObservationRevision: r.observed.LocalizationRevision(),
		Body: r.observationProfile.BodyEnvelope, Side: move.sidestep, LeaseSeconds: g1TrackingMoveLease.Seconds(),
		Requested: requested, Measured: measured, MeasuredBounds: observed, VelocityFromNanos: from.UnixNano(), VelocityToNanos: pose.Captured.UnixNano(),
		Accepted: accepted, AcceptedAtNanos: trackingUnixNanos(move.tracking.acceptedAt), AcceptedCaptureNanos: trackingUnixNanos(move.tracking.acceptedCapture),
		Candidates: candidates, Grid: grid, GridRadius: radius, GridClipped: clipped,
		GridOriginalVoxels: originalVoxels, SerializedLimitBytes: 64 * 1024,
	}
	boundTrackingDiagnostic(diagnostic)
	r.g1TrackingDiagnostics = diagnostic
}

// Leave space for the surrounding native status inside the trace's 256 KiB
// record limit. A clipped snapshot must never be treated as an exact replay.
func boundTrackingDiagnostic(d *G1TrackingDiagnostics) {
	for {
		encoded, err := json.Marshal(d)
		if err != nil || len(encoded) <= d.SerializedLimitBytes {
			return
		}
		d.GridClipped = true
		if len(d.Grid.Voxels) > 0 {
			d.Grid.Voxels = d.Grid.Voxels[:len(d.Grid.Voxels)/2]
		} else {
			// The six-metre grid cap normally keeps rows below 16 KiB.
			// Retain the Stop even if a future grid encoding grows larger.
			d.Grid.Rows = nil
			return
		}
	}
}

func trackingUnixNanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}
