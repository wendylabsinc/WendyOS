package twinrobot

import (
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// The stream owner validates every pose and decodes packets in wire order.
// Building the floor, hazards and wall surfaces is slower than odometry.
// Bound the expensive part to one worker and one replaceable waiting map.
// All queue changes (including abandoning work on a reset) hold r.mu.
type go2MapQueue struct {
	active, waiting *go2Map
	running         bool
	worker          sync.WaitGroup
	replaced        uint64
}

type go2Map struct {
	cloud             *sitenav.CloudWork
	received, started time.Time
	epoch, version    uint64
}

func (m *go2Map) work() *sitenav.CloudWork {
	if m == nil {
		return nil
	}
	return m.cloud
}

func (q *go2MapQueue) checkLocked(r *SiteRobot) {
	for _, m := range []*go2Map{q.active, q.waiting} {
		if m != nil && (m.epoch != r.poseEpoch || m.version != r.typedCloudSequence) {
			q.active, q.waiting = nil, nil
			return
		}
	}
}

func (q *go2MapQueue) poseLocked(r *SiteRobot, now time.Time) {
	q.checkLocked(r)
	q.active.work().AdvancePose(&r.observed, now)
	q.waiting.work().AdvancePose(&r.observed, now)
}

func (q *go2MapQueue) submitLocked(r *SiteRobot, source *observationMailbox, raw []byte, binary bool, received, now time.Time) {
	if r.closed || r.ctx.Err() != nil {
		return
	}
	q.checkLocked(r)
	received = received.Add(-r.observed.ClockOffset)
	w, err := r.observed.PrepareCloud(raw, binary, received, now, q.active.work(), q.waiting.work())
	if err != nil {
		q.active, q.waiting = nil, nil
		r.finishObservationLocked(sitenav.CloudTopic, received, now, time.Time{}, false, err)
		return
	}
	m := &go2Map{cloud: w, received: received, started: now, epoch: r.poseEpoch, version: r.typedCloudSequence}
	if q.running {
		if q.waiting != nil {
			q.replaced++
		}
		q.waiting = m
		return
	}
	q.active, q.running = m, true
	q.worker.Add(1)
	go q.run(r, source, m)
}

func (q *go2MapQueue) run(r *SiteRobot, source *observationMailbox, m *go2Map) {
	defer q.worker.Done()
	for m != nil {
		m.cloud.Extract()
		r.mu.Lock()
		source.mu.Lock()
		closed := source.closed
		source.mu.Unlock()
		q.checkLocked(r)
		if closed || r.closed || r.ctx.Err() != nil {
			q.waiting, q.active = nil, nil
		} else if q.active == m {
			now := time.Now()
			wasRamp := r.observed.Grid.HasRamp()
			err := r.observed.PublishCloud(m.cloud, now)
			if err != nil || r.observed.FloorFault != "" {
				// A skipped or non-navigable predecessor cannot lend evidence to
				// the next map. Let a new packet start a fresh measurement window.
				q.waiting = nil
			}
			r.finishObservationLocked(sitenav.CloudTopic, m.received, now, time.Time{}, wasRamp, err)
			r.lastCloudProcessingMS = time.Since(m.started).Seconds() * 1000
		}
		m = q.waiting
		q.active, q.waiting, q.running = m, nil, m != nil
		r.mu.Unlock()
	}
}
