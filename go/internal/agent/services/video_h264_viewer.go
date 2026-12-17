package services

import "github.com/wendylabsinc/wendy/go/internal/episodeexport"

// h264Viewer follows complete pictures in the background without delaying a
// healthy byte stream. After a subscriber loses a chunk, it discards the
// unfinished picture and dependent pictures, then rejoins at a complete IDR.
// Native/derived captures already supply whole access units and need no
// lookahead. Byte-stream captures reuse the episode export's Annex-B assembler.
type h264Viewer struct {
	units      episodeexport.H264Units
	sets       h264ParameterSets
	recovering bool
}

func (v *h264Viewer) next(frame *videoFrame) []byte {
	if frame.h264Discontinuity {
		v.units.Reset()
		v.recovering = true
	}
	if frame.auAligned {
		v.units.Reset()
		ready, _ := v.sets.inline(frame.data, true)
		if !v.recovering {
			return frame.data
		}
		if !h264RecoveryPoint(ready) {
			return nil
		}
		v.recovering = false
		return ready
	}
	var out []byte
	v.units.Push(frame.data, maxFrameBytes, func(unit []byte) {
		ready, _ := v.sets.inline(unit, true)
		if v.recovering {
			if !h264RecoveryPoint(ready) {
				return
			}
			v.recovering = false
			out = append(out, ready...)
		} else if len(out) > 0 {
			out = append(out, unit...)
		}
	}, func(prefix []byte) {
		// The assembler limit only bounds recovery. A healthy viewer still
		// receives every read. A recovering viewer can remember complete
		// SPS/PPS from this prefix but must keep waiting for a whole IDR.
		v.sets.inline(prefix, false)
	})
	if len(out) > 0 {
		// Everything through this read is contiguous after the complete IDR.
		// Forward its remaining suffix now, and keep parsing it in the background.
		return append(out, v.units.Pending()...)
	}
	if v.recovering {
		return nil
	}
	return frame.data
}

// A continuation slice of an IDR is not a recovery point. This matters when
// the missing bytes included its first slice or an oversized unit was cut.
func h264RecoveryPoint(au []byte) bool {
	header, ok := h264FirstSlice(au)
	if !ok || header+1 >= len(au) || au[header]&0x1f != h264NALIDR || au[header+1]&0x80 == 0 {
		return false
	}
	_, ok = h264RandomAccessOffset(au)
	return ok
}
