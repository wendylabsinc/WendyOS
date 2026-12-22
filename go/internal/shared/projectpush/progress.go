package projectpush

import (
	"sync"
	"time"
)

// Progress aggregates transfer counters across the ≤4 concurrent
// layer-push goroutines started by pushLayersByChunks (maxConcurrentLayerPush).
// Every method is nil-safe — a nil *Progress is a valid "no progress
// tracking" value, so callers never need a separate opt-out check — and every
// method that touches the counters is guarded by a single mutex. Snapshot
// takes that lock just long enough to copy the counters into an immutable
// Snapshot and is the only method safe to call from a renderer
// goroutine (A4's ticker) while push goroutines are still calling
// LayerPlanned/ChunkSent concurrently.
type Progress struct {
	mu sync.Mutex

	now   func() time.Time // clock seam; time.Now in production, injected in tests
	start time.Time

	layersTotal, layersReused, layersPlanned int
	totalChunks, missingChunks, sentChunks   int
	sentBytes, plannedBytes                  int64

	// firstSent, uploadDone and prepareDone split the push into upload time
	// (first chunk sent to last acknowledgement) and device time, so a slow
	// device is not reported as a slow network (WDY-3215). Zero until the
	// corresponding event happens. prepareFailed ends the device phase without
	// a device time: a failed preparation prepared nothing.
	firstSent, uploadDone, prepareDone time.Time
	prepareFailed                      bool

	// warning is a note for after the push, such as the device being short of
	// space for the unpacked image (Warn).
	warning string
}

// NewProgress returns a ready-to-use aggregator with its clock
// started now.
func NewProgress() *Progress {
	return NewProgressWithClock(time.Now)
}

// NewProgressWithClock uses the supplied clock for all phase durations.
func NewProgressWithClock(now func() time.Time) *Progress {
	return &Progress{now: now, start: now()}
}

// SetLayerCounts records the layer-level pre-check result — how many layers
// the image has in total and how many of those the device already holds in
// full (queryPresentLayers), so they are skipped entirely and never chunked.
// Called once, before any per-layer chunk-diff push begins.
func (p *Progress) SetLayerCounts(total, reused int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.layersTotal = total
	p.layersReused = reused
}

// LayerPlanned records one layer's chunk-diff plan, once QueryChunks has told
// us which content hashes the device is missing: the unique-hash count in the
// layer's manifest, how many of those are missing, and the byte total of the
// missing ones (what this layer will actually push over WriteChunks). Called
// once per layer that was not skipped by the layer-level pre-check, from
// whichever of the concurrent push goroutines is handling that layer.
func (p *Progress) LayerPlanned(totalChunks, missing int, missingBytes int64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.layersPlanned++
	p.totalChunks += totalChunks
	p.missingChunks += missing
	p.plannedBytes += missingBytes
}

// ChunkSent records one missing chunk's bytes having been streamed to the
// device (one WriteChunks Send call). Called once per chunk sent, from
// whichever concurrent goroutine is pushing that layer.
func (p *Progress) ChunkSent(n int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.firstSent.IsZero() {
		p.firstSent = p.now()
	}
	p.sentChunks++
	p.sentBytes += int64(n)
}

// UploadFinished records that the device acknowledged every missing chunk.
// From here until PrepareFinished, the push is waiting on the device.
func (p *Progress) UploadFinished() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.uploadDone.IsZero() {
		p.uploadDone = p.now()
	}
}

// PrepareFinished records that the device finished preparing the image (or
// that there was no device-side preparation to wait for). The first of
// PrepareFinished and PrepareFailed ends the device phase.
func (p *Progress) PrepareFinished() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.prepareDone.IsZero() && !p.prepareFailed {
		p.prepareDone = p.now()
	}
}

// PrepareFailed records that device-side preparation failed or was
// cancelled. It prepared nothing (RunContainer does that work during start),
// so the push then reports no device time. The first of PrepareFinished and
// PrepareFailed ends the device phase.
func (p *Progress) PrepareFailed() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.prepareDone.IsZero() {
		p.prepareFailed = true
	}
}

// Warn records a note to print once the push is done, when a live progress
// display no longer owns the terminal.
func (p *Progress) Warn(text string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.warning = text
}

// Snapshot copies the current counters under lock and stamps Elapsed, giving
// the caller an immutable point-in-time view it can format without racing the
// push goroutines still mutating p. Safe to call on a nil *Progress,
// which returns the zero snapshot.
func (p *Progress) Snapshot() Snapshot {
	if p == nil {
		return Snapshot{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	s := Snapshot{
		LayersTotal:   p.layersTotal,
		LayersReused:  p.layersReused,
		LayersPlanned: p.layersPlanned,
		TotalChunks:   p.totalChunks,
		MissingChunks: p.missingChunks,
		SentChunks:    p.sentChunks,
		SentBytes:     p.sentBytes,
		PlannedBytes:  p.plannedBytes,
		Elapsed:       now.Sub(p.start),
		Warning:       p.warning,
	}
	if !p.uploadDone.IsZero() {
		s.Uploaded = true
		if !p.firstSent.IsZero() && p.uploadDone.After(p.firstSent) {
			s.UploadTime = p.uploadDone.Sub(p.firstSent)
		}
		if !p.prepareFailed {
			end := p.prepareDone
			if end.IsZero() {
				end = now
				s.Preparing = true
			} else {
				s.Prepared = true
			}
			if end.After(p.uploadDone) {
				s.DeviceTime = end.Sub(p.uploadDone)
			}
		}
	}
	return s
}

// Snapshot is an immutable mirror of Progress's counters
// plus how long the push has been running. Its rendering methods (Bytes,
// Line, Summary) are pure functions of these fields — no locking, since the
// snapshot cannot change after Snapshot() returns it.
type Snapshot struct {
	// Compressor is set on the observed final snapshot for each push attempt.
	// An empty Compressor means the attempt sent uncompressed chunks.
	Compressor                               string
	LayersTotal, LayersReused, LayersPlanned int
	TotalChunks, MissingChunks, SentChunks   int
	SentBytes, PlannedBytes                  int64
	Elapsed                                  time.Duration
	// UploadTime is the upload time (first chunk sent to last
	// acknowledgement); zero until the upload finishes or when nothing was
	// sent. It also covers host-side work that overlaps the upload
	// (QueryChunks round trips, decompressing and chunking cache-hit layers to
	// read their missing chunks), so a rate derived from it is a lower bound
	// on the wire rate.
	UploadTime time.Duration
	// Uploaded is true once the device acknowledged every missing chunk
	// (UploadFinished), even when the upload was too short for the clock to
	// measure.
	Uploaded bool
	// DeviceTime is how long the device took, after the upload, to finish
	// preparing the image (so far, while Preparing). Zero after PrepareFailed:
	// a failed preparation is not device preparation.
	DeviceTime time.Duration
	// Preparing is true while the upload is done but the device is not.
	Preparing bool
	// Prepared is true once the device finished preparing the image after
	// the upload (PrepareFinished); false while Preparing and after
	// PrepareFailed.
	Prepared bool
	// Warning is a note to print once the push is done; "" when there is none.
	Warning string
}
