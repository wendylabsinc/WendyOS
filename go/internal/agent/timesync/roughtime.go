package timesync

import (
	"context"
	"time"

	"go.uber.org/zap"
)

// backoffSchedule is the delay sequence after a failed Roughtime query.
// Cap waits at a minute so restored internet is discovered promptly even when
// local interfaces and routes do not change.
var backoffSchedule = []time.Duration{
	5 * time.Second,
	30 * time.Second,
	time.Minute,
}

// resyncInterval is the wait after a query that disciplined the clock.
const resyncInterval = 6 * time.Hour

// Confidence levels a Consensus can carry, in descending strength.
const (
	// ConfidenceVerified is a quorum of at least three servers whose intervals
	// intersect.
	ConfidenceVerified = "verified"
	// ConfidenceDegraded is two independent signed responses that agree.
	ConfidenceDegraded = "degraded"
	// ConfidenceUnbounded is one response or none: no interval was agreed.
	ConfidenceUnbounded = "unbounded"
)

// disciplinesClock reports whether a consensus is strong enough to move the
// wall clock.
//
// WHY DEGRADED COUNTS. Two independent Roughtime servers, each response signed
// by a long-term key baked into the image and each interval intersecting the
// other, is strictly stronger evidence than the policy this loop replaced,
// which applied whatever the first server said. It is also stronger than the
// multicast path, which still applies a single relayed response. Requiring
// three left the realistic failure — a device that can reach some Roughtime
// servers but not others, behind a firewall or on a partitioned network — with
// a clock that never advanced at all, and a stale clock fails every
// certificate check on the device. One response remains insufficient: a single
// server can lie on its own, and nothing else contradicts it.
func disciplinesClock(c Consensus) bool {
	return c.Confidence == ConfidenceVerified || c.Confidence == ConfidenceDegraded
}

// RequestDirectSyncOnce interrupts one scheduled wait during this Manager's
// lifetime. A query already in flight finishes before the extra attempt.
func (m *Manager) RequestDirectSyncOnce() {
	if m.directWake != nil {
		m.directWakeOnce.Do(func() { m.directWake <- struct{}{} })
	}
}

// RunDirect queries the baked-in Roughtime servers and disciplines the clock
// from a quorum. The first roaming wake resets the backoff. If that query
// fails, it follows the same retry schedule as any other failed query.
// Blocks until ctx is cancelled. Call as a goroutine.
func (m *Manager) RunDirect(ctx context.Context) {
	attempt := 0
	for ctx.Err() == nil {
		delay := resyncInterval
		if m.syncDirect(ctx, attempt) {
			attempt = 0
		} else {
			delay = backoffSchedule[min(attempt, len(backoffSchedule)-1)]
			attempt++
		}
		select {
		case <-ctx.Done():
			return
		case <-m.directWake:
			attempt = 0
		case <-m.after(delay):
		}
	}
}

func (m *Manager) syncDirect(ctx context.Context, attempt int) bool {
	qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	result, err := m.queryConsensus(qCtx, Servers)
	cancel()
	if err != nil {
		if m.logger != nil {
			m.logger.Warn("timesync: direct Roughtime query failed",
				zap.Error(err), zap.Int("attempt", attempt))
		}
		return false
	}

	m.RecordConsensus(result)
	if !disciplinesClock(result) {
		if m.logger != nil {
			m.logger.Warn("timesync: Roughtime consensus too weak to set the clock; retrying",
				zap.Int("quorum", result.Quorum),
				zap.String("confidence", result.Confidence),
				zap.Int("attempt", attempt))
		}
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	observation := m.applyDirect(result)
	// Keep retrying when reading or writing the clock fails after a quorum.
	return observation.ApplyAttempted && observation.ApplyError == nil && observation.ObservationError == nil
}
