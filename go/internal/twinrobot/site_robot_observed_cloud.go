package twinrobot

import (
	"errors"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// typedCloudWork owns its snapshot. The live pose/controller remain available
// during floor and structural extraction; only publication takes the lock.
type typedCloudWork struct {
	snapshot               sitenav.Observations
	epoch                  uint64
	generation             uint64
	cloudAt, cloudReceived time.Time
	cloudCapture           float64
	arrivalTiming          bool
	shortForwardLease      bool
	commandSequence        uint64
	body                   sitenav.BodyEnvelope
}

func (r *SiteRobot) beginTypedCloudLocked() (typedCloudWork, error) {
	if !r.g1Tracking() {
		return typedCloudWork{}, errors.New("Independent LiDAR requires the G1 tracking profile.")
	}
	if r.closed || r.ctx.Err() != nil {
		return typedCloudWork{}, errors.New("Observation transport is closed.")
	}
	r.typedCloudSequence++
	return typedCloudWork{generation: r.typedCloudSequence, snapshot: r.observed.CloudSnapshot(), epoch: r.poseEpoch,
		cloudAt: r.observed.CloudAt, cloudReceived: r.observed.CloudReceived, cloudCapture: r.observed.CloudCapture,
		arrivalTiming: r.observed.AllowArrivalTime, shortForwardLease: r.observed.ShortForwardLease, commandSequence: r.commandSequence, body: r.observed.Body}, nil
}

// ReceiveCloud accepts points already expressed in the odometry frame. It
// retains the latest pose instead of replaying the older cloud-associated pose.
// The standard cloud decoder checks capture order, freshness and 200 ms skew.
func (r *SiteRobot) ReceiveCloud(points []sitenav.Vertex, captured, received time.Time) error {
	waiting := time.Now()
	r.mu.Lock()
	r.lastObservationLockWaitMS = time.Since(waiting).Seconds() * 1000
	work, err := r.beginTypedCloudLocked()
	r.mu.Unlock()
	if err != nil {
		return err
	}
	started := time.Now()
	err = work.snapshot.ReceiveCloud(points, captured, received, started, .05)
	processing := time.Since(started).Seconds() * 1000
	waiting = time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastObservationLockWaitMS = time.Since(waiting).Seconds() * 1000
	r.lastCloudProcessingMS = processing
	return r.commitTypedCloudLocked(work, captured, received, time.Now(), err)
}

func (r *SiteRobot) commitTypedCloudLocked(work typedCloudWork, captured, received, now time.Time, processingError error) error {
	if r.closed || r.ctx.Err() != nil {
		return errors.New("Observation transport is closed.")
	}
	if r.typedCloudSequence != work.generation || r.poseEpoch != work.epoch || r.observed.CloudCapture != work.cloudCapture ||
		!r.observed.CloudAt.Equal(work.cloudAt) || !r.observed.CloudReceived.Equal(work.cloudReceived) ||
		r.observed.AllowArrivalTime != work.arrivalTiming || r.observed.ShortForwardLease != work.shortForwardLease || r.observed.Body != work.body {
		return errors.New("The processed LiDAR observation was superseded by newer sensor state.")
	}
	// Extraction must not turn a once-fresh packet into fresh data after a
	// long computation, nor pair it with odometry outside the standard gate.
	if processingError == nil && (!sitenav.Fresh(captured, now) || !sitenav.Fresh(received, now) ||
		!sitenav.Fresh(r.observed.Pose.Captured, now) || !sitenav.Fresh(r.observed.Pose.Received, now) ||
		math.Abs(captured.Sub(r.observed.Pose.Captured).Seconds()) > .2) {
		processingError = errors.New("Processed LiDAR and current odometry are stale or out of sync.")
		work.snapshot.CloudAt = time.Time{}
		work.snapshot.Fault = processingError.Error()
	}
	r.observed.CommitCloud(work.snapshot)
	err := processingError
	if err == nil {
		err = r.observed.Ready(now)
	}
	if err != nil {
		if r.moving || r.commandSequence == work.commandSequence {
			r.message = err.Error()
		}
		if r.moving {
			r.stopForReplanLocked()
		}
		return err
	}
	if !r.moving && !r.stopUnconfirmed && r.motionFailure == "" && r.commandSequence == work.commandSequence {
		r.message = "Live LiDAR and odometry."
	}
	return nil
}
