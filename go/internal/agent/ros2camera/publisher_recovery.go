package ros2camera

import (
	"cmp"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/rtps"
)

const (
	// Allow time for the selected camera to start or resume. Probe other
	// writers within the original first-frame deadline.
	writerSilence     = 3 * time.Second
	writerProbe       = 1500 * time.Millisecond
	minProbeWindow    = 200 * time.Millisecond
	maxProbeFailures  = 3
	maxRejectedTrials = 3
	// Match the video service's idle window for an established slow camera.
	writerIdleLimit = 10 * time.Second
)

// Only cameras with multiple matching publishers need recovery state. The
// timer waits for silence or rotates among multiple potential replacements.
type writerRecovery struct {
	// Early listeners share the two physical trial slots but have no
	// place in the rotation until selected by the normal scheduler.
	previews      []*publisherTrial
	candidate     *publisherTrial
	overlap       *publisherTrial
	writers       []rtps.GUID
	cursor        rtps.GUID
	firstProbe    rtps.GUID
	deferred      map[rtps.GUID]int
	hints         map[rtps.GUID]time.Time
	checkedAt     time.Time
	attempts      int
	timer         *time.Timer
	probeDeadline time.Time
}

// A fresh object separates codec state and in-flight work even if a
// subscription is removed and recreated with the same writer GUID.
type publisherTrial struct {
	rtps.Endpoint
	lastFrame          time.Time
	waitingForKeyframe bool
	check              validationSlot
	preview            bool
	previewCheck       validationSlot
	finishing          bool
	failures           int
	h264               h264Probe
}

func (cam *cameraState) nextGrace(success time.Time, candidate bool) time.Duration {
	if !cam.selectedReady || candidate {
		// One picture tells us nothing about cadence. Give the second one
		// twice the startup grace, leaving four seconds to find a backup.
		return 2 * writerSilence
	}
	gap := success.Sub(cam.lastSuccess)
	// Allow one missed picture, but usually reserve three seconds for
	// recovery before native JPEG capture expires. If the measured period
	// itself is longer, allow it to repeat with a little scheduling slack.
	limit := min(writerIdleLimit-minProbeWindow, max(writerIdleLimit-writerSilence, gap+minProbeWindow))
	// A burst cannot bring the existing deadline forward. Carry only the
	// time left so a previous slow interval expires as fast frames arrive.
	return max(cam.grace-gap, writerSilence, min(2*gap, limit))
}

func (m *Manager) syncRecoveryLocked(cam *cameraState, matches []rtps.GUID) {
	if len(matches) < 2 {
		m.stopProbeLocked(cam)
		cam.recovery = nil
		return
	}
	if cam.recovery == nil {
		cam.recovery = &writerRecovery{}
	}
	r := cam.recovery
	// Snapshot order is arbitrary. Keep a stable order across replays.
	slices.SortFunc(matches, compareWriters)
	if !slices.Equal(r.writers, matches) {
		backingOff := r.candidate == nil && r.attempts > 0
		r.writers = matches
		r.resetPass()
		if len(r.previews) > 0 && r.candidate == nil && !backingOff {
			m.prepareBackupsLocked(cam)
		}
		if len(matches) > 3 && r.candidate != nil {
			m.stopPreviewsLocked(cam, 1)
		}
		// When the sole backup is listening, new writers can be
		// announced together or in separate snapshots. Fill the second
		// slot in either case. Preserve an existing rotation unless all
		// backups now fit in the two slots.
		if r.candidate != nil && r.overlap == nil && len(matches) > 2 &&
			(r.timer == nil || len(matches) == 3) {
			for _, guid := range matches {
				if guid != cam.endpoint.GUID && guid != r.candidate.GUID {
					r.overlap = m.subscribeTrialLocked(cam, guid)
					break
				}
			}
			if r.overlap != nil && len(matches) == 3 {
				if r.timer != nil {
					r.timer.Stop()
					r.timer = nil
				}
				return
			}
		}
		if r.overlap != nil && len(matches) > 3 {
			// Two trials are already listening. Advance the older slot
			// first so an announcement cannot evict both readers.
			left := min(writerProbe/2, r.probeWindow(cam))
			r.firstProbe, r.cursor = r.candidate.GUID, r.overlap.GUID
			r.attempts = 2
			if r.timer != nil {
				r.timer.Stop()
			}
			m.scheduleProbeLocked(cam, left)
			return
		}
		// A probe that was last in line may have the whole remaining
		// window. Share it with new writers, without extending a probe
		// or shortening the original publisher's silence grace.
		if r.timer != nil && (backingOff || (r.candidate != nil && len(matches) > 2 &&
			r.probeWindow(cam) < time.Until(r.probeDeadline))) {
			r.timer.Stop()
			r.timer = nil
		}
	}
	if r.timer == nil && cam.subscribed {
		if r.candidate == nil {
			// A coalesced removal can leave an early listener but no
			// scheduled reader. Restart from the original silence deadline.
			m.scheduleProbeLocked(cam, time.Until(cam.lastSuccess.Add(cam.grace)))
		} else if len(matches) > 2 {
			m.scheduleProbeLocked(cam, r.probeWindow(cam))
		}
	}
}

// Listen during the silence grace. With more than two alternatives,
// preview just the likely first choice without advancing the real cursor.
func (m *Manager) prepareBackupsLocked(cam *cameraState) {
	r := cam.recovery
	if !cam.active || !cam.subscribed || cam.readyClosed || r == nil ||
		r.attempts != 0 || r.candidate != nil || r.timer == nil {
		return
	}
	writers := r.writers
	if len(writers) > 3 {
		if len(r.previews) != 0 {
			return
		}
		preview := writerRecovery{writers: writers}
		guid, _ := preview.nextProbe(cam, rtps.GUID{})
		writers = []rtps.GUID{guid}
	}
	for _, guid := range writers {
		if guid == cam.endpoint.GUID || r.trial(guid) != nil {
			continue
		}
		if p := m.openTrialLocked(cam, guid); p != nil {
			p.preview = true
			r.previews = append(r.previews, p)
		}
	}
}

// Return slots to rotation, allowing a pending picture to finish only
// when a physical slot remains. Do not start a new check on that slot.
func (m *Manager) stopPreviewsLocked(cam *cameraState, available int) {
	r := cam.recovery
	for i := len(r.previews) - 1; i >= 0; i-- {
		p := r.previews[i]
		if available > 0 && p.previewCheck != nil {
			p.finishing = true
			available--
		} else {
			m.unsubscribeTrialLocked(cam, p)
		}
	}
}

func (m *Manager) stopProbeLocked(cam *cameraState) {
	if cam.recovery != nil {
		m.stopPreviewsLocked(cam, 0)
		m.stopRotationLocked(cam)
	}
}

func (m *Manager) stopRotationLocked(cam *cameraState) {
	r := cam.recovery
	if r == nil {
		return
	}
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	for r.candidate != nil {
		m.unsubscribeTrialLocked(cam, r.candidate)
	}
}

func (r *writerRecovery) trial(guid rtps.GUID) *publisherTrial {
	if r != nil {
		for _, p := range r.previews {
			if p.GUID == guid {
				return p
			}
		}
		if r.candidate != nil && r.candidate.GUID == guid {
			return r.candidate
		}
		if r.overlap != nil && r.overlap.GUID == guid {
			return r.overlap
		}
	}
	return nil
}

// Remove a trial from recovery without disturbing the other one. Promotion
// keeps its subscription and only detaches it from the trial set.
func (r *writerRecovery) detach(probe *publisherTrial) {
	if probe.preview {
		i := slices.Index(r.previews, probe)
		r.previews = slices.Delete(r.previews, i, i+1)
		return
	}
	if probe == r.candidate {
		r.candidate = r.overlap
	}
	r.overlap = nil
}

func (m *Manager) unsubscribeTrialLocked(cam *cameraState, probe *publisherTrial) {
	probe.check.cancel()
	probe.previewCheck.cancel()
	delete(m.byWriter, writerKey{cam.participant, probe.GUID})
	cam.participant.Unsubscribe(probe.GUID)
	cam.recovery.detach(probe)
}

// A silent backup might just be slow. A repeatedly malformed one consumes
// the shared lease's work budget, so unsubscribe until the next probe.
func (m *Manager) rejectProbeFrame(cam *cameraState, key writerKey, probe *publisherTrial, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := cam.recovery
	// Do not charge a replacement reader for a prior trial's failure.
	if m.byWriter[key] != cam || r.trial(key.guid) != probe {
		return
	}
	probe.failures++
	if !probe.finishing && probe.failures < maxProbeFailures {
		return
	}
	m.logger.Debug("pausing malformed ROS 2 camera publisher", zap.String("topic", cam.Topic),
		zap.Stringer("writer", key.guid), zap.Error(err))
	if probe.preview {
		m.unsubscribeTrialLocked(cam, probe)
		return
	}
	// A rejected source cannot immediately reclaim its slot. Keep a
	// count across subscriptions so two damaged writers cannot take
	// turns displacing one another indefinitely.
	if len(r.writers) > 2 {
		r.deferHint(key.guid)
		r.deferred[key.guid]++
	}
	m.unsubscribeTrialLocked(cam, probe)
	if r.candidate != nil {
		// A competing writer's next picture can precede the next timer.
		// Refill the freed slot without cutting the other trial short.
		if r.attempts > 1 && len(r.hints) > 0 && m.ctx.Err() == nil {
			if active, _ := r.activeBackup(cam, false); active != (rtps.GUID{}) {
				r.overlap = m.subscribeTrialLocked(cam, active)
			}
		}
		if r.timer == nil && len(r.writers) > 2 {
			m.scheduleProbeLocked(cam, r.probeWindow(cam))
		}
		return // Preserve the other H.264 trial and its original deadline.
	}
	// A rejected candidate no longer needs its full listening window.
	// Advance promptly on the first pass, then keep the normal backoff.
	if r.timer == nil {
		m.scheduleProbeLocked(cam, r.probeWindow(cam))
		r.attempts++
	} else if len(r.writers) > 2 && r.attempts < len(r.writers) {
		r.timer.Stop()
		m.scheduleProbeLocked(cam, minProbeWindow)
	}
}

func (m *Manager) watchWriterLocked(cam *cameraState) {
	r := cam.recovery
	if r == nil || !cam.subscribed {
		return
	}
	r.resetPass()
	if len(r.previews) == 0 && r.candidate == nil && r.timer != nil && r.timer.Stop() {
		r.timer.Reset(cam.grace)
		return
	}
	m.stopProbeLocked(cam)
	m.scheduleProbeLocked(cam, time.Until(cam.lastSuccess.Add(cam.grace)))
}

func (r *writerRecovery) resetPass() {
	r.attempts = 0
	r.deferred = nil
	r.hints = nil
	r.checkedAt = time.Time{}
}

// A zero entry records an extra turn. Positive counts record rejected
// trials, which may retry on fresh traffic at the end of the first pass.
func (r *writerRecovery) deferHint(guid rtps.GUID) {
	if r.deferred == nil {
		r.deferred = make(map[rtps.GUID]int)
	}
	if _, ok := r.deferred[guid]; !ok {
		r.deferred[guid] = 0
	}
}

func (r *writerRecovery) nextActivityCheck(left time.Duration) time.Duration {
	interval := writerProbe
	if r.overlap != nil {
		// Look for more writers at the shared rotation cadence even if
		// the spare reader joined partway through a longer turn.
		interval /= 2
	}
	return min(left, interval, max(minProbeWindow, left/2))
}

func (m *Manager) scheduleProbeLocked(cam *cameraState, delay time.Duration) {
	r := cam.recovery
	// A writer can start after its turn with no discovery change. Reuse
	// the rotation timer during the first pass, keeping activity evidence
	// across turns so even short probes can observe slow senders.
	now := time.Now()
	r.probeDeadline = now.Add(delay)
	// Rejecting the last trial can put the next reader into backoff
	// while a viewer is still waiting. Keep checking for traffic on
	// the spare slot during that first backoff, even with one trial.
	waiting := now.Before(cam.lastSuccess.Add(cam.viewerTimeout()))
	firstBackoff := r.attempts == len(r.writers) && waiting
	checkLate := r.candidate != nil && len(r.writers) > 2 && (r.attempts < len(r.writers) || firstBackoff)
	if r.overlap != nil {
		checkLate = len(r.writers) > 3 && !r.overlap.finishing && waiting
	}
	if checkLate {
		if r.checkedAt.IsZero() {
			r.checkedAt = now
		}
		delay = r.nextActivityCheck(delay)
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		cam.pumpMu.Lock()
		defer cam.pumpMu.Unlock()
		m.mu.Lock()
		defer m.mu.Unlock()
		// Stop cannot recall an already queued callback.
		if cam.recovery != r || r.timer != timer || m.ctx.Err() != nil {
			return
		}
		var late rtps.GUID
		if checkLate && r.candidate != nil {
			active, confirmed := r.activeBackup(cam, true)
			ok := active != (rtps.GUID{})
			// After the initial turn, a first hint can be the only
			// chance to hear a returning writer. Keep the current reader
			// and continue the rotation if others still need a turn.
			if ok && r.attempts > 1 && r.overlap == nil {
				r.overlap = m.subscribeTrialLocked(cam, active)
				if r.overlap != nil {
					r.timer = nil
					if len(r.writers) > 3 {
						m.scheduleProbeLocked(cam, max(minProbeWindow, time.Until(r.probeDeadline)))
					}
					return
				}
			}
			if confirmed && r.candidate.check == nil {
				// Two H.264 sources can send identical dependent pictures
				// until the only keyframe before the deadline. Keep the
				// current reader for the rest of its turn and listen to at
				// most one other active writer. Share the validation budget.
				if left := time.Until(r.probeDeadline); r.overlap == nil && r.candidate.waitingForKeyframe && left > 0 {
					r.deferHint(active)
					r.overlap = m.subscribeTrialLocked(cam, active)
					m.scheduleProbeLocked(cam, left)
					return
				}
				late = active
			} else {
				left := time.Until(r.probeDeadline)
				next := r.nextActivityCheck(left)
				if ok {
					next = min(left, minProbeWindow)
				}
				if left > 0 {
					timer.Reset(next)
					return
				}
			}
		}
		r.timer = nil
		// When every backup is already listening, rotation can only
		// lose a keyframe. Discovery or rejection restarts the timer if
		// another writer needs a slot. A finishing trial must still exit.
		if r.candidate != nil && (len(r.writers) == 2 ||
			(len(r.writers) == 3 && r.overlap != nil && !r.overlap.finishing)) {
			return
		}
		m.startNextProbeLocked(cam, late)
	})
	r.timer = timer
}

// Give the newer reader a full shared turn unless the older one has
// a full turn of fresher traffic. A single delayed packet should not
// displace a trial that is waiting for its next picture.
func (r *writerRecovery) continuingTrial(cam *cameraState, next *publisherTrial) *publisherTrial {
	if next == r.overlap {
		return r.candidate
	}
	if next == r.candidate {
		return r.overlap
	}
	since := time.Now().Add(-writerSilence)
	var candidateAt, overlapAt time.Time
	for _, ep := range cam.participant.Endpoints() {
		if !ep.LastData.After(since) || !ep.LastData.After(cam.lastSuccess) {
			continue
		}
		switch ep.GUID {
		case r.overlap.GUID:
			overlapAt = ep.LastData
		case r.candidate.GUID:
			candidateAt = ep.LastData
		}
	}
	if candidateAt.Sub(overlapAt) > writerProbe/2 {
		return r.candidate
	}
	return r.overlap
}

func (m *Manager) startNextProbeLocked(cam *cameraState, late rtps.GUID) {
	r := cam.recovery
	// A picture received before rotation may still be in the decoder.
	// Keep it eligible while the next reader starts on time. Never hold
	// more than two trials, even with a slow or backlogged decoder.
	var pending *publisherTrial
	if r.candidate != nil && r.candidate.check != nil {
		pending = r.candidate
	}
	if r.overlap != nil && r.overlap.check != nil {
		if pending != nil {
			m.scheduleProbeLocked(cam, minProbeWindow)
			return
		}
		pending = r.overlap
	}
	// An overlapping writer may now get its regular turn. Keep the
	// same subscription so settings received just before the timer
	// can still decode a keyframe received just after it.
	guid, window := r.nextProbe(cam, late)
	next := r.trial(guid)
	if next != nil && next.preview {
		// With two backups keep the previous reader listening without
		// spending another turn. It may have the only usable keyframe.
		if len(r.writers) == 3 && r.candidate != nil && pending == nil {
			previous := r.candidate
			r.detach(previous)
			previous.preview = true
			r.previews = append(r.previews, previous)
		}
		next = nil // subscribeTrialLocked transfers the existing reader.
	}
	// With two active trials and more writers waiting, rotate one
	// slot per half-window. Each new reader normally gets a full
	// window, and a silent arrival cannot monopolize both slots.
	share := r.overlap != nil && !r.overlap.finishing && len(r.writers) > 3
	keep := pending
	if share {
		window = min(window, writerProbe/2)
		if keep == nil || keep == next {
			keep = r.continuingTrial(cam, next)
		}
	}
	if next != nil {
		r.detach(next)
		next.finishing = false
	}
	if keep != nil && keep != next {
		r.detach(keep)
		// The pending trial will need the second slot.
		if len(r.previews) > 0 && r.previews[0].GUID != guid {
			m.stopPreviewsLocked(cam, 0)
		}
	}
	m.stopRotationLocked(cam)
	if next == nil {
		next = m.subscribeTrialLocked(cam, guid)
	}
	r.candidate = next
	if keep != nil && keep != next {
		keep.finishing = !share
		if share || next == nil {
			r.candidate, r.overlap = keep, next
		} else {
			r.overlap = keep
		}
	}
	if r.candidate == nil || len(r.writers) > 2 {
		if late == (rtps.GUID{}) {
			r.attempts++
		}
		m.scheduleProbeLocked(cam, window)
	}
}

func (m *Manager) subscribeTrialLocked(cam *cameraState, guid rtps.GUID) *publisherTrial {
	r := cam.recovery
	// Transfer an existing reader without losing its subscription or
	// codec settings. A scheduled turn gets its own validation budget.
	p := r.trial(guid)
	if p != nil && p.preview {
		r.detach(p)
		p.preview = false
		p.finishing = false
		p.failures = 0
		p.lastFrame = time.Time{}
	}
	// Retain the other early listener only while both backups fit.
	if r.candidate != nil {
		m.stopPreviewsLocked(cam, 0)
	} else if len(r.writers) > 3 {
		m.stopPreviewsLocked(cam, 1)
	}
	if p != nil {
		return p
	}
	return m.openTrialLocked(cam, guid)
}

func (m *Manager) openTrialLocked(cam *cameraState, guid rtps.GUID) *publisherTrial {
	ep := rtps.Endpoint{GUID: guid, Topic: cam.endpoint.Topic, Type: cam.endpoint.Type}
	if err := cam.participant.Subscribe(ep); err != nil {
		return nil
	}
	m.byWriter[writerKey{cam.participant, guid}] = cam
	return &publisherTrial{Endpoint: ep}
}

func (r *writerRecovery) nextProbe(cam *cameraState, late rtps.GUID) (rtps.GUID, time.Duration) {
	window := r.probeWindow(cam)
	if late != (rtps.GUID{}) {
		// One extra turn for new, sustained activity. Preserve the normal
		// cursor and allow time for another picture from a slow sender.
		r.deferHint(late)
		return late, max(writerProbe, window)
	}
	// Keep our place even if the discovery snapshot changed size.
	i, found := slices.BinarySearchFunc(r.writers, r.cursor, compareWriters)
	if found {
		i++
	}
	guid := r.writers[i%len(r.writers)]
	// Only the first two turns can jump during the first pass. If the
	// second jumps ahead, the rotation may wrap past the first
	// writer before we have tried all the others. Skip it once.
	firstPass := r.attempts > 0 && r.attempts < len(r.writers)-1
	for guid == cam.endpoint.GUID || (firstPass && guid == r.firstProbe) {
		i++
		guid = r.writers[i%len(r.writers)]
	}
	// Prefer recent activity on the first two turns. If the last
	// trial was rejected and no reader remains, check once more
	// before starting the longer second pass.
	restart := r.candidate == nil && r.attempts == len(r.writers)-1
	if len(r.writers) > 2 && (r.attempts < 2 || restart) {
		if active, _ := r.activeBackup(cam, false); active != (rtps.GUID{}) && (r.attempts == 0 || active != r.cursor) {
			guid = active
			if r.attempts == 0 {
				// Give a sparse source extra time, but leave at least
				// half a probe for the next writer if available.
				window += min(writerProbe, max(0, window-writerProbe/2))
			}
		}
	}
	if r.attempts == 0 {
		r.firstProbe = guid
	}
	r.cursor = guid
	return guid, window
}

// Look for other active writers in stable order. The current trial may
// receive only setup or dependent pictures while another has usable video.
// Traffic only guides scheduling. A valid picture is still required.
func (r *writerRecovery) activeBackup(cam *cameraState, recheck bool) (active rtps.GUID, confirmed bool) {
	var at time.Time
	// A packet can arrive after the endpoint copy but before Endpoints
	// returns. Start the next interval before the read, including the
	// first lookup. A rotation must not discard an interval in progress.
	since, now := r.checkedAt, time.Now()
	if recheck || since.IsZero() {
		r.checkedAt = now
	}
	// Only bring a turn forward if a slot is quiet. When both trials
	// have traffic, shortening either turn can lose its next keyframe.
	busy := 0
	recent := now.Add(-writerSilence)
	for _, ep := range cam.participant.Endpoints() {
		if p := r.trial(ep.GUID); p != nil && !p.preview {
			if ep.LastData.After(recent) && ep.LastData.After(cam.lastSuccess) {
				busy++
			}
			continue
		}
		if !ep.LastData.After(cam.lastSuccess) || ep.GUID == cam.endpoint.GUID {
			continue
		}
		if recheck && ep.LastData.Before(since) {
			continue
		}
		if ep.Topic != cam.endpoint.Topic || ep.Type != cam.endpoint.Type {
			continue
		}
		if _, ok := slices.BinarySearchFunc(r.writers, ep.GUID, compareWriters); !ok {
			continue
		}
		if rejected, deferred := r.deferred[ep.GUID]; deferred {
			// Only a timer check can retry a rejected writer. Allow one
			// failed trial and two retries, then rely on normal rotation.
			if !recheck || r.attempts < len(r.writers)-1 || rejected == 0 || rejected >= maxRejectedTrials {
				continue
			}
		}
		// Retain the last observation through trial changes. A rejected
		// publisher needs a newer packet to earn a retry, but should
		// not have to send two more before we start listening again.
		previous, seen := r.hints[ep.GUID]
		newer := ep.LastData.After(previous)
		if recheck && !newer {
			continue
		}
		if r.hints == nil {
			r.hints = make(map[rtps.GUID]time.Time)
		}
		r.hints[ep.GUID] = ep.LastData
		// Prefer a second observation, then the most recent traffic.
		// A snapshot can split two simultaneous streams. Treat traffic
		// in the shortest probe window as tied and use stable GUID order.
		repeated := seen && newer
		if confirmed && !repeated {
			continue
		}
		observed := ep.LastData
		if now.Sub(observed) < minProbeWindow {
			observed = now
		}
		if repeated != confirmed || observed.After(at) ||
			(observed.Equal(at) && compareWriters(ep.GUID, active) < 0) {
			active, at, confirmed = ep.GUID, observed, repeated
		}
	}
	if busy == 2 {
		return rtps.GUID{}, false
	}
	return active, confirmed
}

func compareWriters(a, b rtps.GUID) int {
	if c := slices.Compare(a.Prefix[:], b.Prefix[:]); c != 0 {
		return c
	}
	return cmp.Compare(a.EntityID, b.EntityID)
}

func (cam *cameraState) viewerTimeout() time.Duration {
	if cam.readyClosed {
		return writerIdleLimit
	}
	return firstFrameTimeout
}

// Give each backup one continuous share of the remaining deadline. Short
// disjoint probes can miss every sparse frame. A sole backup stays subscribed
// indefinitely, so only a failed attempt needs a retry timer.
func (r *writerRecovery) probeWindow(cam *cameraState) time.Duration {
	backups := len(r.writers) - 1
	initial := writerProbe
	if backups > 1 {
		timeout := cam.viewerTimeout()
		initial = (timeout - cam.grace) / time.Duration(backups)
		if left := backups - r.attempts; left > 0 {
			// Discovery may arrive after the silence timer was due.
			initial = min(initial, time.Until(cam.lastSuccess.Add(timeout))/time.Duration(left))
		}
	}
	// Rotate at most five times a second and back off on each full pass.
	return min(writerIdleLimit, max(minProbeWindow, initial)<<min(r.attempts/backups, 6))
}
