package episodeexport

import "bytes"

// H264Lookahead covers a four-byte start code, the NAL header and the first
// byte of first_mb_in_slice. That is enough to confirm a picture boundary.
const H264Lookahead = 6

// H264Units reuses the episode assembler for a live Annex-B stream. It keeps
// at most limit bytes of one unfinished access unit plus boundary lookahead.
// The owner must serialize calls. Emitted byte slices are valid only during
// emit; callers retaining them must copy them.
type H264Units struct {
	assembler h264Assembler
}

// Reset discards an unfinished picture after a transport discontinuity. It
// must not flush: the missing bytes may belong to that picture.
func (u *H264Units) Reset() { u.assembler = h264Assembler{} }

// Pending returns the unconfirmed suffix for inspecting decoder settings.
// It is read-only, valid until the next operation, and unsafe to forward.
func (u *H264Units) Pending() []byte { return u.assembler.data }

// Compact releases a large picture buffer while preserving the start of the
// next picture and its scan state.
func (u *H264Units) Compact() { u.assembler.data = bytes.Clone(u.assembler.data) }

// BeforeLoss probes the first bytes of a gap for a boundary, then resets.
// A start code may straddle the gap. A picture extending even one byte into
// the gap must be discarded. No byte of prefix is ever emitted.
func (u *H264Units) BeforeLoss(prefix []byte, emit func([]byte, uint64)) {
	defer u.Reset()
	a := &u.assembler
	if !a.hasVCL || len(prefix) == 0 {
		return
	}
	// Reuse the assembler's slice and boundary rules on just the unscanned
	// tail. A full-size picture must never be copied just to inspect a gap.
	pending, start := a.data, a.scan
	var probe [2 * H264Lookahead]byte
	n := copy(probe[:], pending[start:])
	end := n + copy(probe[n:n+H264Lookahead], prefix)
	a.data, a.scan = probe[:end], 0
	a.chunks = a.chunks[:1] // retain the pending picture's first-byte timestamp
	a.chunks[0].end = end
	a.emit = func(tail []byte, stamp int64) error {
		if emit != nil && len(tail) <= n {
			emit(pending[:start+len(tail)], uint64(stamp))
		}
		emit = nil // only the picture started before the gap is eligible
		return nil
	}
	_ = a.drain(false)
}

// Push emits complete access units with the timestamp of their first byte.
// For an over-limit picture, oversized receives a bounded prefix instead
// so the caller can inspect its headers.
// Neither callback may retain its input. There is no EOF flush, since a live
// stream ending does not establish that its final picture was complete.
func (u *H264Units) Push(payload []byte, stamp uint64, limit int, emit func([]byte, uint64), oversized func([]byte)) {
	defer func() {
		// Do not retain a caller's output buffers through its callbacks.
		u.assembler.emit, u.assembler.skip = nil, nil
	}()
	if limit <= 0 {
		u.Reset()
		return
	}
	for len(payload) > 0 {
		a := &u.assembler
		a.emit = func(unit []byte, first int64) error {
			if len(unit) > limit {
				oversized(unit[:limit])
			} else {
				emit(unit, uint64(first))
			}
			return nil
		}
		a.skip = func(cameraIndexLine) {}
		n := min(len(payload), limit+H264Lookahead-len(a.data))
		// Grow on demand, bounding the backing allocation as well as length.
		if size := len(a.data) + n; size > cap(a.data) {
			capacity := max(size, 2*cap(a.data))
			if capacity >= limit {
				// Leave room for the delimiter without copying a full picture.
				capacity = limit + H264Lookahead
			}
			grown := make([]byte, len(a.data), capacity)
			copy(grown, a.data)
			a.data = grown
		}
		a.data = append(a.data, payload[:n]...)
		payload = payload[n:]
		if last := len(a.chunks) - 1; last >= 0 && a.chunks[last].frame.CanonicalEpisodeNanos == int64(stamp) {
			a.chunks[last].end = len(a.data)
		} else {
			a.chunks = append(a.chunks, h264Chunk{end: len(a.data), frame: cameraIndexLine{CanonicalEpisodeNanos: int64(stamp)}})
		}
		_ = a.drain(false) // callbacks above cannot fail
		if len(a.data) >= limit+H264Lookahead {
			// Preserve only boundary lookahead, never the incomplete large picture.
			oversized(a.data[:limit])
			a.consume(limit)
			*a = h264Assembler{data: bytes.Clone(a.data), chunks: a.chunks}
		}
		// Only the first byte and a possible split delimiter need their
		// timestamps. Coalesce all scanned bytes into the first read, even
		// when every incoming read contains just one byte.
		if len(a.chunks) > 1 && a.chunks[0].end < a.scan {
			a.chunks[0].end = a.scan
			kept := a.chunks[:1]
			for _, c := range a.chunks[1:] {
				if c.end > a.scan {
					kept = append(kept, c)
				}
			}
			a.chunks = kept
		}
	}
}
