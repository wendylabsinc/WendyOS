package robotspatial

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"math"
	"reflect"
	"time"

	"github.com/wendylabsinc/wendy/go/world/production/internal/derivedreader"
	"github.com/wendylabsinc/wendy/go/world/production/jws"
	"github.com/wendylabsinc/wendy/go/world/production/serviceorigin"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
)

func digest(raw []byte) string { d := sha256.Sum256(raw); return hex.EncodeToString(d[:]) }
func finite(v float64) bool    { return !math.IsNaN(v) && !math.IsInf(v, 0) }
func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// project only accepts originals already returned by the verified reader. It
// rechecks their original windows against the final clock for this whole query.
func project(item derivedreader.Item[spatialrecord.Observation], source Source, now Clock) (Position, error) {
	var signed serviceorigin.SignedRecord
	var record serviceorigin.Record
	var claims serviceorigin.DelegationClaims
	if digest(item.EnvelopeJSON) != item.EnvelopeSHA256 || jws.DecodeStrict(item.EnvelopeJSON, &signed) != nil || digest(signed.Record) != item.RecordSHA256 || jws.DecodeStrict(signed.Record, &record) != nil || jws.DecodeStrict(signed.Delegation.Claims, &claims) != nil || len(signed.Delegation.ChainDER) < 1 || record.Epoch != item.Version.Epoch || record.Sequence != item.Version.Sequence {
		return Position{}, ErrRefused
	}
	leaf, err := x509.ParseCertificate(signed.Delegation.ChainDER[0])
	if err != nil {
		return Position{}, ErrRefused
	}
	o, physicalUntil, err := spatialrecord.ValidatePublication(record.Publication)
	if err != nil || !reflect.DeepEqual(o, item.Payload) || o.Kind != "pose" || record.Scope.Device != source.Device || record.Scope.App != source.App || record.Scope.Service != source.Service || record.Publication.Stream != source.Stream || record.DelegationSHA256 != digest(signed.Delegation.Claims) || now.SampleClockDomain != spatialrecord.ClockDomain(o.RunID) {
		return Position{}, ErrRefused
	}
	p := record.Publication
	if p.Timing.SampleTime.After(now.SampleTime) || time.Unix(0, o.CapturedUnixNS).After(now.PhysicalLatest) || now.PhysicalEarliest.UnixMilli() < record.IssuedAtUnixMS || now.PhysicalEarliest.UnixMilli() < claims.IssuedAtUnixMS || now.PhysicalEarliest.Before(leaf.NotBefore) {
		return Position{}, ErrRefused
	}
	physicalUntil = earlier(physicalUntil, time.UnixMilli(record.ExpiresAtUnixMS))
	physicalUntil = earlier(physicalUntil, time.UnixMilli(claims.ExpiresAtUnixMS))
	physicalUntil = earlier(physicalUntil, leaf.NotAfter)
	sampleUntil := o.SampleTime().Add(p.TTL - max(p.Timing.ErrorBound, p.Timing.AgeHint))
	if !now.SampleTime.Before(sampleUntil) || !now.PhysicalLatest.Before(physicalUntil) {
		return Position{}, ErrUnavailable
	}
	return Position{RobotID: o.RobotID, Source: source, Observation: o, EnvelopeJSON: bytes.Clone(item.EnvelopeJSON), EnvelopeSHA256: item.EnvelopeSHA256, RecordSHA256: item.RecordSHA256, Version: item.Version, SampleValidUntil: sampleUntil, PhysicalValidUntil: physicalUntil, TimingErrorBound: p.Timing.ErrorBound}, nil
}

func relation(a, b Position, maxSkew time.Duration) (RelativePose, error) {
	x, y := a.Observation, b.Observation
	if a.RobotID == b.RobotID || x.Validate() != nil || y.Validate() != nil || x.Kind != "pose" || y.Kind != "pose" || x.Frame != y.Frame || x.BlueprintSHA256 != y.BlueprintSHA256 || x.RunID != y.RunID || x.SimulationEpoch != y.SimulationEpoch || x.SimulationAnchorUnixNS != y.SimulationAnchorUnixNS || x.Axes != y.Axes || maxSkew <= 0 {
		return RelativePose{}, ErrRefused
	}
	skew := x.SampleTime().Sub(y.SampleTime())
	if skew < 0 {
		skew = -skew
	}
	if a.TimingErrorBound < 0 || b.TimingErrorBound < 0 || skew > maxSkew || a.TimingErrorBound > maxSkew-skew || b.TimingErrorBound > maxSkew-skew-a.TimingErrorBound {
		return RelativePose{}, ErrUnavailable
	}
	r := RelativePose{SampleSkewNS: int64(skew), CovarianceMeaning: "ENU position difference covariance upper bound 2*(C_requester+C_helper), unknown cross-correlation; distance variance bounded by its trace; source uncertainty uncalibrated; no motion extrapolation"}
	for i := 0; i < 3; i++ {
		r.DeltaENU[i] = y.PositionM[i] - x.PositionM[i]
		r.DistanceM += r.DeltaENU[i] * r.DeltaENU[i]
		for j := 0; j < 3; j++ {
			r.PositionCovariance[i*3+j] = 2 * (x.Covariance[i*6+j] + y.Covariance[i*6+j])
		}
	}
	r.DistanceM = math.Sqrt(r.DistanceM)
	// Norm is 1-Lipschitz. Its variance is at most the covariance trace,
	// including at zero separation where a linearized radial variance fails.
	v := r.PositionCovariance[0] + r.PositionCovariance[4] + r.PositionCovariance[8]
	r.DistanceVarianceBoundM2 = &v
	// Orientation of helper in requester coordinates, conjugate(q_a)*q_b.
	q, p := x.QuaternionWXYZ, y.QuaternionWXYZ
	r.QuaternionWXYZ = [4]float64{q[0]*p[0] + q[1]*p[1] + q[2]*p[2] + q[3]*p[3], q[0]*p[1] - q[1]*p[0] - q[2]*p[3] + q[3]*p[2], q[0]*p[2] + q[1]*p[3] - q[2]*p[0] - q[3]*p[1], q[0]*p[3] - q[1]*p[2] + q[2]*p[1] - q[3]*p[0]}
	return r, nil
}
