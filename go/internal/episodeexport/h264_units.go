package episodeexport

import "bytes"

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

// Pending returns the unfinished suffix. It is read-only and valid only until
// the next Push or Reset. A caller that has just rejoined at a complete IDR may
// forward this suffix and return to normal byte streaming without duplicating
// the completed units emitted by Push.
func (u *H264Units) Pending() []byte { return u.assembler.data }

// Compact releases a large recovery buffer while preserving the start of the
// next picture and its scan state.
func (u *H264Units) Compact() { u.assembler.data = bytes.Clone(u.assembler.data) }

// Push emits only complete access units. For an over-limit picture, oversized
// receives a bounded prefix instead so the caller can inspect its headers.
// Neither callback may retain its input. There is no EOF flush, since a live
// stream ending does not establish that its final picture was complete.
func (u *H264Units) Push(payload []byte, limit int, emit, oversized func([]byte)) {
	defer func() {
		// Do not retain a caller's output buffers through its callbacks.
		u.assembler.emit, u.assembler.skip = nil, nil
	}()
	if limit <= 0 {
		u.Reset()
		return
	}
	// Four start-code bytes, a NAL header and first_mb_in_slice are sufficient
	// for the existing assembler to establish the next access-unit boundary.
	const lookahead = 6
	for len(payload) > 0 {
		a := &u.assembler
		a.emit = func(unit []byte, _ int64) error {
			if len(unit) > limit {
				oversized(unit[:limit])
			} else {
				emit(unit)
			}
			return nil
		}
		a.skip = func(cameraIndexLine) {}
		n := min(len(payload), limit+lookahead-len(a.data))
		// Grow on demand, bounding the backing allocation as well as length.
		if size := len(a.data) + n; size > cap(a.data) {
			capacity := max(size, 2*cap(a.data))
			if capacity >= limit {
				// Leave room for the delimiter without copying a full picture.
				capacity = limit + lookahead
			}
			grown := make([]byte, len(a.data), capacity)
			copy(grown, a.data)
			a.data = grown
		}
		a.data = append(a.data, payload[:n]...)
		payload = payload[n:]
		// Live framing needs no per-read episode ledger. One placeholder avoids
		// accumulating a metadata entry for every single-byte transport read.
		a.chunks = []h264Chunk{{end: len(a.data)}}
		_ = a.drain(false) // callbacks above cannot fail
		if len(a.data) >= limit+lookahead {
			// Preserve only boundary lookahead, never the incomplete large picture.
			oversized(a.data[:limit])
			tail := append([]byte(nil), a.data[len(a.data)-lookahead:]...)
			u.Reset()
			u.assembler.data = tail
		}
	}
}
