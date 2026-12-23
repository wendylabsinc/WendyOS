package sitenav

import (
	"crypto/sha256"
	"errors"
	"slices"
	"time"
)

// SupervisedArrivalMaxAge bounds the age of the last fully bracketed
// gateway receipt. It is not a bound on the sensor's capture time.
const SupervisedArrivalMaxAge = 300 * time.Millisecond

const (
	arrivalBracket = 150 * time.Millisecond
	arrivalMinGap  = 20 * time.Millisecond
	arrivalScans   = 3
)

// All events come from one ordered Go2 data channel. Each accepted map
// requires an earlier and a later sport pose, both independently stamped.
// Keep recent occupancy fingerprints even when continuity is lost so a
// frozen map or a short loop cannot establish a fresh window after a reset.
type supervisedArrival struct {
	seen   [64][sha256.Size]byte
	next   int
	window arrivalWindow
}

type arrivalWindow struct {
	poseReceived, poseCaptured time.Time
	pending, confirmed         time.Time
	count                      int
}

func (a *supervisedArrival) reset() { a.window = arrivalWindow{} }

func (a *supervisedArrival) pose(p Pose, now time.Time) {
	a.window.pose(p, now)
}

func (w *arrivalWindow) pose(p Pose, now time.Time) {
	if !freshWithin(p.Received, now, arrivalBracket) || !freshWithin(p.Captured, now, arrivalBracket) ||
		!freshWithin(p.Captured, p.Received, arrivalBracket) ||
		!p.Received.After(w.poseReceived) || !p.Captured.After(w.poseCaptured) {
		*w = arrivalWindow{}
		return
	}
	if p.Received.Sub(w.poseReceived) > arrivalBracket || p.Captured.Sub(w.poseCaptured) > arrivalBracket {
		*w = arrivalWindow{}
	}
	if !w.pending.IsZero() {
		if !p.Received.After(w.pending) || p.Received.Sub(w.pending) > arrivalBracket {
			*w = arrivalWindow{}
			return
		}
		w.confirmed, w.pending = w.pending, time.Time{}
		w.count = min(w.count+1, arrivalScans)
	}
	w.poseReceived, w.poseCaptured = p.Received, p.Captured
}

func (a *supervisedArrival) scan(occupancy []byte, stamp string, received, now time.Time) {
	// Only the observed firmware's six-digit mantissa (1.792944e+09).
	// The wire decoder already checked epoch against sport capture time,
	// source rollback, gateway high-water mark and odometry continuity.
	if len(stamp) != 12 || stamp[1] != '.' || stamp[8:] != "e+09" {
		a.reset()
		return
	}
	digest := sha256.Sum256(occupancy)
	if slices.Contains(a.seen[:], digest) {
		a.reset()
		return
	}
	a.seen[a.next] = digest
	a.next = (a.next + 1) % len(a.seen)
	w := &a.window
	if !freshWithin(received, now, arrivalBracket) || !received.After(w.poseReceived) ||
		!freshWithin(w.poseReceived, now, arrivalBracket) || !freshWithin(w.poseCaptured, now, arrivalBracket) ||
		received.Sub(w.poseReceived) > arrivalBracket || !w.pending.IsZero() ||
		received.Sub(w.confirmed) < arrivalMinGap {
		a.reset()
		return
	}
	if received.Sub(w.confirmed) > SupervisedArrivalMaxAge {
		w.confirmed, w.count = time.Time{}, 0
	}
	w.pending = received
}

// SupervisedArrivalReady evaluates transport evidence only. Call while
// holding the observation lock at route admission and on each control tick.
// It neither changes normal Ready checks nor authorizes autonomous use.
func (o *Observations) SupervisedArrivalReady(now time.Time) error {
	if !o.TrackSupervisedArrival || !o.AllowArrivalTime || !o.UsingArrivalTime || !o.TimingUnavailable {
		return errors.New("Supervised LiDAR arrival checks are unavailable.")
	}
	if err := o.Ready(now); err != nil {
		return err
	}
	w := &o.arrival.window
	if w.count < arrivalScans {
		return errors.New("Waiting for three distinct Go2 LiDAR maps with advancing odometry.")
	}
	latest := w.confirmed
	// While the next pose is in flight, the previous complete bracket may
	// still attest to continuity. Never extend its deadline with the new map.
	if !w.pending.IsZero() {
		if !freshWithin(w.pending, now, arrivalBracket) {
			return errors.New("Go2 odometry did not follow the latest LiDAR map in time.")
		}
		latest = w.pending
	}
	if !o.CloudReceived.Equal(latest) || !o.CloudAt.Equal(latest) ||
		!w.poseReceived.Equal(o.Pose.Received) || !w.poseCaptured.Equal(o.Pose.Captured) ||
		!freshWithin(w.confirmed, now, SupervisedArrivalMaxAge) ||
		!freshWithin(w.poseReceived, now, arrivalBracket) || !freshWithin(w.poseCaptured, now, arrivalBracket) {
		return errors.New("Waiting for current Go2 LiDAR arrivals and timestamped odometry.")
	}
	return nil
}
