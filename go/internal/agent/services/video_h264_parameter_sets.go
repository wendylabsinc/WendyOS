package services

import (
	"bytes"
	"maps"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"go.uber.org/zap"
)

// h264ParameterSetCacheBytes bounds what one capture remembers. A camera's SPS
// and PPS together are tens to a few hundred bytes; the bound only stops a
// misbehaving device from making the agent hold, and add to every keyframe,
// megabytes of something labelled a parameter set.
const h264ParameterSetCacheBytes = 64 << 10

// h264MaxPPSID is the largest pic_parameter_set_id H.264 allows.
const h264MaxPPSID = 255

// h264ParameterSets remembers a stream's parameter sets for insertion ahead
// of an IDR that arrives without them.
//
// A decoder can start on an IDR only if it has the SPS and PPS the picture
// refers to. A camera may send those once, when the stream starts, and never
// again; some UVC H.264 firmware does. The capture is shared by every consumer
// of its hub, so whoever joins later (a second viewer, an episode recording, a
// pre-roll ring, the loopback pump after a rejoin) would wait for an IDR it
// can start on and never get one. The GStreamer and IP camera producers repeat
// the sets with `h264parse config-interval=-1`; this does the same for the one
// producer that has no parser in it.
//
// The native capture, hub and viewers each own their cache. When the hub
// shares a snapshot with viewers, its maps stay immutable until copied.
type h264ParameterSets struct {
	// Keep the newest definition of each ID. A later keyframe can switch
	// between previously advertised settings without repeating them.
	sps, pps map[int][]byte
	shared   bool
	// size is the bytes held in sps and pps, within h264ParameterSetCacheBytes.
	size int
	// Cache only one serialized group, keyed by its SPS.
	annexB   []byte
	annexSPS int
}

// h264Inlining says what inline did with a buffer.
type h264Inlining int

const (
	// h264Unchanged: the buffer goes on as it came. It holds no IDR, its IDR
	// already follows an SPS and a PPS, or it is not a whole access unit.
	h264Unchanged h264Inlining = iota
	// h264Inlined: the remembered parameter sets were put ahead of the IDR.
	h264Inlined
	// h264MissingParameterSets: an IDR came without parameter sets and could
	// not be given them, so it goes on as it came.
	h264MissingParameterSets
)

// inline takes one buffer dequeued from the camera and returns it with the
// remembered parameter sets inserted when it is an IDR access unit lacking
// them. whole is false for a buffer the maxFrameBytes cap cut short.
//
// Every other buffer comes back as the same slice, so a camera that already
// sends SPS and PPS with each IDR is forwarded exactly as before. "Lacking" is
// the consumers' own test, h264RandomAccessOffset: no SPS followed by a PPS
// ahead of the IDR.
func (p *h264ParameterSets) inline(au []byte, whole bool) ([]byte, h264Inlining) {
	if at := p.insertionPoint(au, whole); at >= 0 {
		return h264Insert(au, at, p.asAnnexB(h264SlicePPSID(au, true)))
	}
	return au, h264Unchanged
}

// insertionPoint remembers complete parameter sets and returns the offset at
// which an IDR needs them, or -1. A recovering viewer can send them separately
// without copying a large picture or changing the native capture's size limit.
func (p *h264ParameterSets) insertionPoint(au []byte, whole bool) int {
	return p.scan(au, whole, -1, nil)
}

// During recovery only the PPS named by the IDR counts as an inline PPS.
// A negative requiredPPS keeps the normal capture path independent of slice parsing.
func (p *h264ParameterSets) scan(au []byte, whole bool, requiredPPS int, pending *h264PendingSets) int {
	// insertAt is where the sets would go: behind the last access unit
	// delimiter, SPS or PPS, else ahead of the first NAL unit. A delimiter has
	// to stay first and SEI can depend on the SPS, so the sets go between them.
	insertAt := -1
	lastSPS, havePPS := -1, false
	start, header, ok := h264NextNAL(au, 0)
	for ok {
		if insertAt < 0 {
			insertAt = start
		}
		// The walk ends at the first slice, before its payload is searched for
		// a further start code: V4L2 delivers one picture per buffer, so what
		// follows is the rest of that picture and by far most of the bytes.
		nalType := au[header] & 0x1f
		switch nalType {
		case h264NALIDR:
			if !whole {
				return -1
			}
			// Random-access readers start at the last SPS. On recovery
			// make sure the required pair is available from there.
			if lastSPS >= 0 && havePPS {
				ref, valid := h264ReferencedSPS(p.pps[requiredPPS])
				if requiredPPS < 0 || valid && ref == lastSPS {
					return -1
				}
			}
			return insertAt
		case 1, 2, 3, 4: // a slice of a picture that is not an IDR
			if requiredPPS >= 0 {
				return insertAt
			}
			return -1
		}
		next, nextHeader, more := h264NextStartCode(au, header+1)
		end := len(au)
		if more {
			end = next
		}
		switch nalType {
		case h264NALSPS, h264NALPPS:
			nal := au[header:end]
			if !more && whole {
				// Only the last NAL lacks a delimiter. Preserve the exact
				// bytes of delimited sets for episode export comparisons.
				nal = bytes.TrimRight(nal, "\x00")
			}
			id := p.observe(nalType, nal, more || whole)
			if pending != nil {
				if nalType == h264NALSPS {
					delete(pending.sps, id)
				} else {
					pending.inlinePPS(id, nal, p)
				}
			}
			if nalType == h264NALSPS {
				lastSPS, havePPS = id, false
			} else if requiredPPS < 0 || id == requiredPPS {
				havePPS = true
			}
			insertAt = end
		case h264NALAUD:
			insertAt = end
			if pending != nil {
				pending.afterAUD = end
			}
		}
		start, header, ok = next, nextHeader, more && nextHeader < len(au)
	}
	return -1
}

// h264Insert returns a copy of au with the remembered sets at offset at. au itself
// is left alone: the capture loop owns it.
func h264Insert(au []byte, at int, sets []byte) ([]byte, h264Inlining) {
	// The hub drops a frame over maxFrameBytes. Growing an IDR past that would
	// take a keyframe away from the viewers who can already decode it.
	if sets == nil || len(au)+len(sets) > maxFrameBytes {
		return au, h264MissingParameterSets
	}
	out := make([]byte, 0, len(au)+len(sets))
	out = append(out, au[:at]...)
	out = append(out, sets...)
	return append(out, au[at:]...), h264Inlined
}

// observe records a complete set or invalidates a superseded definition.
// An interrupted update can prove an old value wrong, never supply a new one.
func (p *h264ParameterSets) observe(kind byte, nal []byte, complete bool) int {
	sets, parseID := &p.pps, h264PPSID
	if kind == h264NALSPS {
		sets, parseID = &p.sps, h264SPSID
	}
	id, ok := parseID(nal)
	if !ok {
		return -1
	}
	old := (*sets)[id]
	if !complete {
		// Zeros after the entire old set can be padding or a split
		// separator. A changed zero within the set is evidence too.
		if old == nil || bytes.HasPrefix(old, nal) ||
			bytes.Equal(bytes.TrimRight(old, "\x00"), bytes.TrimRight(nal, "\x00")) {
			return id
		}
		nal = nil
	}
	if bytes.Equal(old, nal) {
		return id
	}
	if p.shared {
		// Queued pictures can still refer to the current definitions.
		// The NALs themselves are immutable, so copy just the maps.
		p.sps, p.pps = maps.Clone(p.sps), maps.Clone(p.pps)
		p.shared = false
	}
	if kept := p.replace(old, nal); kept != nil {
		if *sets == nil {
			*sets = make(map[int][]byte)
		}
		(*sets)[id] = kept
	} else {
		delete(*sets, id)
	}
	return id
}

// replace returns a copy of nal to hold in place of old, or nil when it would
// not fit the bound. old is given up either way: the camera has replaced it,
// so it is no longer what a decoder should be handed.
func (p *h264ParameterSets) replace(old, nal []byte) []byte {
	p.annexB = nil
	p.size -= len(old)
	if p.size+len(nal) > h264ParameterSetCacheBytes {
		return nil
	}
	p.size += len(nal)
	return bytes.Clone(nal)
}

// asAnnexB returns one SPS, followed by its PPSs in ID order. Including
// unrelated PPSs would leave a fresh decoder with missing SPS references.
func (p *h264ParameterSets) asAnnexB(ppsID int) []byte {
	ref, ok := h264ReferencedSPS(p.pps[ppsID])
	if !ok || p.sps[ref] == nil {
		return nil
	}
	if p.annexB == nil || p.annexSPS != ref {
		p.annexSPS = ref
		startCode := []byte{0, 0, 0, 1}
		// A large picture may have handed the previous group directly to
		// gRPC. Its bytes must remain immutable after Send.
		p.annexB = append(startCode, p.sps[ref]...)
		for id := 0; id <= h264MaxPPSID; id++ {
			if nal := p.pps[id]; nal != nil {
				if sps, valid := h264ReferencedSPS(nal); valid && sps == ref {
					p.annexB = append(append(p.annexB, startCode...), nal...)
				}
			}
		}
	}
	return p.annexB
}

// h264ExpGolomb reads one unsigned Exp-Golomb code of body, starting at bit,
// and returns the bit behind it. The bits are read as they lie: the fields read
// this way sit directly behind a NAL header and are too short to hold an
// emulation prevention byte, which needs two zero bytes ahead of it.
func h264ExpGolomb(body []byte, bit int) (value, next int, ok bool) {
	readBit := func() (int, bool) {
		if bit >= len(body)*8 {
			return 0, false
		}
		b := int(body[bit/8]>>(7-bit%8)) & 1
		bit++
		return b, true
	}
	zeros := 0
	for {
		b, more := readBit()
		if !more || zeros > 16 {
			return 0, 0, false
		}
		if b == 1 {
			break
		}
		zeros++
	}
	for i := 0; i < zeros; i++ {
		b, more := readBit()
		if !more {
			return 0, 0, false
		}
		value = value<<1 | b
	}
	return 1<<zeros - 1 + value, bit, true
}

// h264PPSID reads pic_parameter_set_id, the first field of a PPS NAL unit.
func h264PPSID(nal []byte) (id int, ok bool) {
	if len(nal) < 2 {
		return 0, false
	}
	id, _, ok = h264ExpGolomb(nal[1:], 0)
	if !ok || id > h264MaxPPSID {
		return 0, false
	}
	return id, true
}

func h264SPSID(sps []byte) (int, bool) {
	// Skip the NAL header, profile, constraint flags and level.
	if len(sps) < 5 {
		return 0, false
	}
	id, _, ok := h264ExpGolomb(sps[4:], 0)
	return id, ok && id <= 31
}

func h264ReferencedSPS(pps []byte) (int, bool) {
	if len(pps) < 2 {
		return 0, false
	}
	_, bit, ok := h264ExpGolomb(pps[1:], 0)
	if !ok {
		return 0, false
	}
	ref, _, ok := h264ExpGolomb(pps[1:], bit)
	return ref, ok && ref <= 31
}

// h264FirstSlice finds the header byte of an access unit's first coded slice.
// An access unit without one holds no picture: parameter sets, a delimiter or
// SEI alone.
func h264FirstSlice(au []byte) (header int, found bool) {
	for _, header, ok := h264NextNAL(au, 0); ok; _, header, ok = h264NextNAL(au, header+1) {
		switch au[header] & 0x1f {
		case 1, 2, h264NALIDR:
			return header, true
		}
	}
	return 0, false
}

func h264HasCodedPicture(au []byte) bool {
	_, found := h264FirstSlice(au)
	return found
}

// h264PictureIsBidirectional reports whether an access unit's picture is coded
// in B slices, read off its first slice header (first_mb_in_slice, then
// slice_type). A decoder hands such a picture back before pictures it was given
// earlier.
func h264PictureIsBidirectional(au []byte) bool {
	header, found := h264FirstSlice(au)
	if !found {
		return false
	}
	_, bit, ok := h264ExpGolomb(au[header+1:], 0)
	if !ok {
		return false
	}
	sliceType, _, ok := h264ExpGolomb(au[header+1:], bit)
	return ok && sliceType%5 == 1
}

// nativeH264Emit returns the emit callback for one native V4L2 H.264 capture.
// Each dequeued buffer goes to broadcast as it came, except an IDR that lacks
// parameter sets, which is first given the ones the camera sent earlier in the
// same capture (see h264ParameterSets).
//
// What it remembers lives in the returned callback, which the capture loop
// calls from its own goroutine only. Make one per capture and never share it
// between captures.
func (s *VideoService) nativeH264Emit(path string, broadcast func([]byte, frameTimestamp, agentpb.VideoCodec) bool) func([]byte, frameTimestamp) bool {
	var (
		sets            h264ParameterSets
		inlined, missed bool // each is logged once per capture, not once per keyframe
	)
	return func(data []byte, stamp frameTimestamp) bool {
		// Driver errors invalidate the entire buffer. A local size cap only
		// cuts the tail, so inline(false) can still learn delimited settings.
		stamp.native = stamp.auAligned
		if stamp.nativeFlags&v4l2BufFlagError != 0 {
			stamp.h264Damaged = true
			return broadcast(data, stamp, agentpb.VideoCodec_VIDEO_CODEC_H264)
		}
		stamp.h264Damaged = !stamp.auAligned
		data, result := sets.inline(data, stamp.auAligned)
		switch {
		case result == h264Inlined && !inlined:
			inlined = true
			s.logger.Info("camera sends H.264 keyframes without SPS/PPS; repeating the ones it sent earlier so late viewers and recordings can start",
				zap.String("device", path))
		case result == h264MissingParameterSets && !missed:
			missed = true
			s.logger.Warn("H.264 keyframe has no SPS/PPS and none could be added; a viewer or recording that joins now cannot start decoding",
				zap.String("device", path))
		}
		return broadcast(data, stamp, agentpb.VideoCodec_VIDEO_CODEC_H264)
	}
}
