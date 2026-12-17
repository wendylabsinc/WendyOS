package services

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/episodeexport"
)

// A high-detail 4K IDR can span many wire messages. Only a viewer that has
// lost bytes buffers a whole picture up to this limit, which has room for an
// uncompressed 4K RGB image and bounds a source that never ends its picture.
const maxH264RecoveryBytes = 32 << 20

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

func (v *h264Viewer) forward(frame *videoFrame, send func([]byte) error) error {
	if frame.h264Discontinuity {
		// An interrupted IDR may contain the only copy of the decoder
		// settings. Keep only NALs delimited before the missing bytes.
		v.sets.insertionPoint(v.units.Pending(), false)
		v.units.Reset()
		v.recovering = true
	}
	if frame.auAligned {
		v.units.Reset()
		return v.picture(frame.data, send)
	}
	if !v.recovering {
		// Track decoder settings in the background. Reaching the parser's
		// limit has no effect on a healthy viewer's byte stream.
		v.units.Push(frame.data, maxFrameBytes, func(unit []byte) {
			v.sets.insertionPoint(unit, true)
		}, func(prefix []byte) {
			v.sets.insertionPoint(prefix, false)
		})
		return send(frame.data)
	}

	var err error
	compact := false
	v.units.Push(frame.data, maxH264RecoveryBytes, func(unit []byte) {
		compact = true
		if err == nil {
			err = v.picture(unit, send)
		}
	}, func(prefix []byte) {
		compact = true
		v.sets.insertionPoint(prefix, false)
		if err == nil && h264StartsIDR(prefix) && len(v.sets.asAnnexB()) > 0 {
			err = status.Errorf(codes.ResourceExhausted, "H.264 recovery keyframe exceeds %d bytes", maxH264RecoveryBytes)
		}
	})
	if err != nil {
		v.units.Reset()
		return err
	}
	if compact {
		// Only the suffix of this read can remain. Release any large backing
		// allocation even when a dependent picture exceeded the budget.
		v.units.Compact()
	}
	if !v.recovering && len(v.units.Pending()) > 0 {
		// The unfinished suffix follows a complete IDR without a gap.
		return send(v.units.Pending())
	}
	return nil
}

// picture runs only for a whole access unit. Keep it together when it fits.
// For a larger picture, send cached settings at their normal insertion point
// after AUD and before SEI without copying the picture.
func (v *h264Viewer) picture(unit []byte, send func([]byte) error) error {
	at := v.sets.insertionPoint(unit, true)
	if !v.recovering {
		return send(unit)
	}
	if at >= 0 {
		if !h264StartsIDR(unit) {
			return nil
		}
		if ready, result := v.sets.insert(unit, at); result == h264Inlined {
			v.recovering = false
			return send(ready)
		}
		sets := v.sets.asAnnexB()
		if len(sets) == 0 {
			return nil
		}
		if at > 0 {
			if err := send(unit[:at]); err != nil {
				return err
			}
		}
		if err := send(sets); err != nil {
			return err
		}
		unit = unit[at:]
	} else if !h264RecoveryPoint(unit) {
		return nil
	}
	v.recovering = false
	return send(unit)
}

// A continuation slice of an IDR is not a recovery point. This matters when
// the missing bytes included its first slice or an oversized unit was cut.
func h264StartsIDR(au []byte) bool {
	header, ok := h264FirstSlice(au)
	return ok && header+1 < len(au) && au[header]&0x1f == h264NALIDR && au[header+1]&0x80 != 0
}

func h264RecoveryPoint(au []byte) bool {
	if !h264StartsIDR(au) {
		return false
	}
	_, ok := h264RandomAccessOffset(au)
	return ok
}
