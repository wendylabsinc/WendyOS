package ros2camera

import (
	"cmp"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/rtps"
)

const (
	// Allow time for the selected camera to start or resume, then try one
	// other writer at a time within the original first-frame deadline.
	writerSilence    = 3 * time.Second
	writerProbe      = 1500 * time.Millisecond
	maxProbeFailures = 3
	// Match the video service's idle window for an established slow camera.
	writerIdleLimit = 10 * time.Second
)

// Only cameras with multiple matching publishers need recovery state. The
// timer waits for silence or rotates among multiple potential replacements.
type writerRecovery struct {
	candidate *rtps.Endpoint
	writers   []rtps.GUID
	cursor    rtps.GUID
	attempts  int
	failures  int
	timer     *time.Timer
	lastFrame time.Time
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
		r.attempts = 0
	}
	r.writers = matches
	if r.timer == nil {
		if r.candidate == nil {
			m.watchWriterLocked(cam)
		} else if len(matches) > 2 {
			m.scheduleProbeLocked(cam, r.probeWindow())
		}
	}
}

func (m *Manager) stopProbeLocked(cam *cameraState) {
	r := cam.recovery
	if r == nil {
		return
	}
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	m.unsubscribeCandidateLocked(cam)
}

func (m *Manager) unsubscribeCandidateLocked(cam *cameraState) {
	r := cam.recovery
	if ep := r.candidate; ep != nil {
		delete(m.byWriter, writerKey{cam.participant, ep.GUID})
		cam.participant.Unsubscribe(ep.GUID)
		r.candidate = nil
	}
}

// A silent backup might just be slow. A repeatedly malformed one consumes
// the shared lease's work budget, so unsubscribe until the next probe.
func (m *Manager) rejectProbeFrame(cam *cameraState, key writerKey, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := cam.recovery
	if m.byWriter[key] != cam || r == nil || r.candidate == nil || r.candidate.GUID != key.guid {
		return
	}
	r.failures++
	if r.failures < maxProbeFailures {
		return
	}
	m.logger.Debug("pausing malformed ROS 2 camera publisher", zap.String("topic", cam.Topic),
		zap.Stringer("writer", key.guid), zap.Error(err))
	m.unsubscribeCandidateLocked(cam)
	// Multiple backups already have a rotation timer. Give a sole backup
	// the same bounded backoff without disturbing the original publisher.
	if r.timer == nil {
		m.scheduleProbeLocked(cam, r.probeWindow())
		r.attempts++
	}
}

func (m *Manager) watchWriterLocked(cam *cameraState) {
	r := cam.recovery
	if r == nil || !cam.subscribed {
		return
	}
	r.attempts = 0
	if r.candidate == nil && r.timer != nil && r.timer.Stop() {
		r.timer.Reset(cam.grace)
		return
	}
	m.stopProbeLocked(cam)
	m.scheduleProbeLocked(cam, time.Until(cam.lastSuccess.Add(cam.grace)))
}

func (m *Manager) scheduleProbeLocked(cam *cameraState, delay time.Duration) {
	r := cam.recovery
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
		r.timer = nil
		if r.candidate != nil && len(r.writers) == 2 {
			return // Keep the sole backup listening, even for sparse frames.
		}
		m.stopProbeLocked(cam)
		// Keep our place even if the discovery snapshot changed size.
		i, found := slices.BinarySearchFunc(r.writers, r.cursor, compareWriters)
		if found {
			i++
		}
		guid := r.writers[i%len(r.writers)]
		if guid == cam.endpoint.GUID {
			guid = r.writers[(i+1)%len(r.writers)]
		}
		r.cursor = guid
		// The reader announcement matches the original DDS topic and type.
		ep := rtps.Endpoint{GUID: guid, Topic: cam.endpoint.Topic, Type: cam.endpoint.Type}
		if err := cam.participant.Subscribe(ep); err == nil {
			r.candidate = &ep
			r.failures = 0
			r.lastFrame = time.Time{}
			m.byWriter[writerKey{cam.participant, ep.GUID}] = cam
		}
		if r.candidate == nil || len(r.writers) > 2 {
			m.scheduleProbeLocked(cam, r.probeWindow())
			r.attempts++
		}
	})
	r.timer = timer
}

func compareWriters(a, b rtps.GUID) int {
	if c := slices.Compare(a.Prefix[:], b.Prefix[:]); c != 0 {
		return c
	}
	return cmp.Compare(a.EntityID, b.EntityID)
}

// Share the first-frame budget across the matching writers, with at most
// four rotations per second per camera. For sustained silence,
// widen successive passes to reduce discovery traffic and avoid repeatedly
// missing the same sparse frames. A silent single alternate never rotates.
func (r *writerRecovery) probeWindow() time.Duration {
	n := len(r.writers)
	initial := max(250*time.Millisecond, min(writerProbe, (firstFrameTimeout-writerSilence)/time.Duration(n)))
	// Six doublings take even the shortest window beyond the idle limit.
	sweeps := r.attempts / (n - 1)
	return min(writerIdleLimit, initial<<min(sweeps, 6))
}
