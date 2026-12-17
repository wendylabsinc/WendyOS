package services

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/episodeexport"
)

// A high-detail 4K IDR can span many wire messages. Grow on demand up to a
// ceiling with room for an uncompressed 4K RGB image, even if a source never
// ends its picture.
const maxH264RecoveryBytes = 32 << 20

// h264GapPrefix copies just enough bytes from consecutive dropped reads to
// identify a boundary. These bytes are never part of a viewer's payload.
type h264GapPrefix struct {
	data [episodeexport.H264Lookahead]byte
	n    int
}

func (p *h264GapPrefix) add(data []byte) {
	p.n += copy(p.data[p.n:], data)
}

// If the entire gap was shorter than a delimiter, the first few bytes of
// the following reads finish the probe. Until then, at most five bytes of
// the new stream can arrive beside the held picture.
type h264Gap struct {
	units      episodeexport.H264Units
	prefix     h264GapPrefix
	recovering bool
}

// A start code may begin in the last three bytes we kept, or exactly at
// the gap. Use the prefix only to locate that boundary. Only the producer
// can supply a complete set that crossed the gap.
func (g *h264Gap) rememberSettings(sets *h264ParameterSets) {
	pending := g.units.Pending()
	var probe [3 + 4]byte
	n := copy(probe[:], pending[max(0, len(pending)-3):])
	end := n + copy(probe[n:], g.prefix.data[:g.prefix.n])
	if start, _, ok := h264NextStartCode(probe[:end], 0); ok && start <= n {
		sets.insertionPoint(pending[:len(pending)-n+start], true)
		return
	}
	sets.insertionPoint(pending, false)
}

// h264Viewer admits only whole pictures to the stream. Native and derived
// captures supply whole access units. Byte streams must wait for the next
// boundary because the next missing read could cut the current picture.
type h264Viewer struct {
	units            episodeexport.H264Units
	sets             h264ParameterSets
	recovering       bool
	gap              *h264Gap
	awaitingSettings bool
	nextSettings     *h264ParameterSets
}

func (v *h264Viewer) forward(frame *videoFrame, send func([]byte, uint64) error) error {
	if frame.h264Damaged {
		if frame.nativeFlags&v4l2BufFlagError == 0 {
			v.sets.insertionPoint(frame.data, false)
		}
		v.units.Reset()
		v.gap = nil
		v.recovering = true
		v.awaitingSettings, v.nextSettings = true, nil
		return nil
	}
	var err error
	compact := false
	oversized := func(prefix []byte) {
		compact = true
		v.sets.insertionPoint(prefix, false)
		// During recovery a dependent picture would have been skipped anyway.
		if err == nil && (!v.recovering || h264StartsIDR(prefix)) {
			err = status.Errorf(codes.ResourceExhausted, "H.264 picture exceeds %d bytes", maxH264RecoveryBytes)
		}
	}
	emit := func(unit []byte, stamp uint64) {
		if err != nil {
			return
		}
		if len(unit) > maxH264RecoveryBytes {
			oversized(unit[:maxH264RecoveryBytes])
			return
		}
		compact = compact || cap(unit) > maxFrameBytes
		// A new viewer may have joined between two slices of a picture.
		if !v.recovering && h264PictureStart(unit) == 0 {
			return
		}
		err = v.picture(unit, func(data []byte) error { return send(data, stamp) })
	}

	if frame.h264Discontinuity {
		v.awaitingSettings, v.nextSettings = true, nil
		// Keep only settings delimited before the missing bytes. Even a
		// second gap during recovery may interrupt the only copy of an SPS.
		if frame.h264GapPrefix.n == 0 {
			v.sets.insertionPoint(v.units.Pending(), false)
			v.gap = nil
		} else if v.gap == nil && len(v.units.Pending()) > 0 {
			v.gap = &h264Gap{units: v.units, recovering: v.recovering}
		}
		if v.gap != nil {
			v.gap.prefix.add(frame.h264GapPrefix.data[:frame.h264GapPrefix.n])
		}
		v.units.Reset()
		v.recovering = true
	}
	if v.awaitingSettings && frame.h264Settings != nil {
		v.awaitingSettings, v.nextSettings = false, frame.h264Settings
	}
	if gap := v.gap; gap != nil {
		gap.prefix.add(frame.data)
		if gap.prefix.n == len(gap.prefix.data) || frame.auAligned {
			gap.rememberSettings(&v.sets)
			v.recovering = gap.recovering
			gap.units.BeforeLoss(gap.prefix.data[:gap.prefix.n], emit)
			v.gap = nil
			v.recovering = true
			if err != nil {
				return err
			}
		}
	}
	// A short read can reveal a slice header before we have enough bytes
	// to resolve the gap. Finish the preceding picture with its own sets.
	if v.gap == nil && v.nextSettings != nil {
		v.sets, v.nextSettings = *v.nextSettings, nil
	}
	if frame.auAligned {
		v.units.Reset()
		return v.picture(frame.data, func(data []byte) error { return send(data, frame.tsNs) })
	}

	v.units.Push(frame.data, frame.tsNs, maxH264RecoveryBytes, emit, oversized)
	if err != nil {
		v.units.Reset()
		return err
	}
	if compact {
		// A short pending suffix should not pin a large picture.
		v.units.Compact()
	}
	return nil
}

// picture runs only for a whole access unit. Keep it together when it fits.
// For a larger picture, send cached settings at their normal insertion point
// after AUD and before SEI without copying the picture.
func (v *h264Viewer) picture(unit []byte, send func([]byte) error) error {
	if !v.recovering {
		v.sets.insertionPoint(unit, true)
		return send(unit)
	}
	// Continue collecting settings even from pictures we cannot use yet.
	ppsID := h264IDRPPSID(unit)
	at := v.sets.scan(unit, true, ppsID)
	ref, ok := h264ReferencedSPS(v.sets.pps[ppsID])
	if !ok || v.sets.sps[ref] == nil {
		return nil
	}
	if at >= 0 {
		sets := v.sets.asAnnexB(ppsID)
		if ready, result := h264Insert(unit, at, sets); result == h264Inlined {
			v.recovering = false
			return send(ready)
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
	}
	v.recovering = false
	return send(unit)
}

// h264PictureStart returns the first slice's NAL type, or zero if the
// picture starts with a continuation slice (first_mb_in_slice != 0).
func h264PictureStart(au []byte) byte {
	header, ok := h264FirstSlice(au)
	if !ok || header+1 >= len(au) || au[header+1]&0x80 == 0 {
		return 0
	}
	return au[header] & 0x1f
}

func h264StartsIDR(au []byte) bool { return h264PictureStart(au) == h264NALIDR }

// h264IDRPPSID returns the PPS named by an IDR's first slice, or -1.
func h264IDRPPSID(au []byte) int {
	header, ok := h264FirstSlice(au)
	if !ok || header+1 >= len(au) || au[header]&0x1f != h264NALIDR {
		return -1
	}
	body := au[header+1:]
	if body[0]&0x80 == 0 { // first_mb_in_slice must be zero
		return -1
	}
	sliceType, bit, ok := h264ExpGolomb(body, 1)
	if !ok || sliceType > 9 {
		return -1
	}
	id, _, ok := h264ExpGolomb(body, bit)
	if !ok || id > h264MaxPPSID {
		return -1
	}
	return id
}
