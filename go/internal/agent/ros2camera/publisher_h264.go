package ros2camera

import (
	"bytes"
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/agent/camera"
)

// One probe belongs to one subscription. Never use a previous publisher's
// parameter sets, even if the new encoder uses the same IDs.
type h264Probe struct {
	sps, pps map[int][]byte
	size     int
}

// Keep just the latest definition of each ID. DDS buffers can contain much
// more than the settings and must not be retained between samples.
func (p *h264Probe) remember(sets *map[int][]byte, id int, nal []byte) bool {
	old := (*sets)[id]
	if bytes.Equal(old, nal) {
		return true
	}
	p.size -= len(old)
	if p.size+len(nal) > camera.H264ParameterSetCacheBytes {
		delete(*sets, id)
		return false
	}
	if *sets == nil {
		*sets = make(map[int][]byte)
	}
	(*sets)[id] = bytes.Clone(nal)
	p.size += len(nal)
	return true
}

// keyframe waits for a decoder entry point without writing setup packets
// or dependent pictures to the original feed. A nil result without an error
// means a normal mid-stream join is still waiting for the encoder's IDR.
func (p *h264Probe) keyframe(frame Frame) ([]byte, error) {
	data := frame.Data
	// Native V4L2 capture truncates a single buffer above 2 MiB.
	const maxBytes = 2 << 20
	if len(data) > maxBytes {
		return nil, errors.New("oversized H.264 replacement")
	}
	// Bound work even for a writer that never sends a coded picture.
	prefix := data[:min(len(data), camera.H264ParameterSetCacheBytes)]
	insert, lastSPS := 0, -1
	var inline [256]bool
	for _, h, ok := camera.H264NextNAL(prefix, 0); ok; {
		kind := data[h] & 31
		switch kind {
		case 1, 2: // inter pictures cannot start a fresh decoder
			return nil, nil
		case 5:
			id, valid := h264PicturePPS(data[h:])
			if !valid || !hasIDRData(frame, h) {
				return nil, errors.New("invalid H.264 replacement slice")
			}
			pps := p.pps[id]
			ref, valid := camera.H264ReferencedSPS(pps)
			if !valid || p.sps[ref] == nil {
				return nil, nil
			}
			if ref == lastSPS && inline[id] {
				return data, nil
			}
			// Keep any access unit delimiter first. SEI can depend on
			// the SPS, so put the settings ahead of it and the picture.
			start := []byte{0, 0, 0, 1}
			if len(data)+len(p.sps[ref])+len(pps)+2*len(start) > maxBytes {
				return nil, errors.New("oversized H.264 replacement with settings")
			}
			return bytes.Join([][]byte{data[:insert], start, p.sps[ref], start, pps, data[insert:]}, nil), nil
		}
		next, header, more := camera.H264NextStartCode(prefix, h+1)
		if !more {
			if len(prefix) < len(data) {
				return nil, errors.New("oversized H.264 replacement headers")
			}
			next = len(data)
		}
		nal := bytes.TrimRight(data[h:next], "\x00")
		switch kind {
		case 7:
			// After profile, constraints and level, even the shortest SPS
			// needs more than one byte for the IDs, frame size and flags.
			id, valid := camera.H264SPSID(nal)
			if !valid || len(nal) < 6 || nal[0]&0x80 != 0 || nal[0]&0x60 == 0 || !p.remember(&p.sps, id, nal) {
				return nil, errors.New("invalid H.264 sequence parameter set")
			}
			lastSPS, insert = id, next
			clear(inline[:])
		case 8:
			// The shortest PPS has 16 syntax bits plus rbsp_stop_one_bit.
			id, valid := camera.H264PPSID(nal)
			if !valid || len(nal) < 4 || nal[0]&0x80 != 0 || nal[0]&0x60 == 0 || !p.remember(&p.pps, id, nal) {
				return nil, errors.New("invalid H.264 picture parameter set")
			}
			inline[id], insert = true, next
		case 9:
			insert = next
		}
		h, ok = header, more && header < len(prefix)
	}
	return nil, nil
}

// h264HasPicture keeps setup-only traffic from resetting an established
// stream's silence timer. Inter pictures can count once the stream is live.
func h264HasPicture(data []byte) bool {
	h, ok := camera.H264FirstSlice(data)
	if !ok {
		return false
	}
	_, ok = h264PicturePPS(data[h:])
	return ok
}

// Read only the first slice's leading fields. An Annex B start code, later
// SEI data or zero padding cannot supply bits missing from a short slice.
func h264PicturePPS(slice []byte) (int, bool) {
	// At most 25 bits for the first three fields, plus the minimum below
	// and lookahead for a following four-byte start code.
	body := slice[1:min(len(slice), 1+6+4)]
	if end, _, ok := camera.H264NextStartCode(body, 0); ok {
		body = body[:end]
	}
	body = bytes.TrimRight(body, "\x00")
	kind, id, bit, ok := camera.H264SliceHeader(body)
	if !ok || slice[0]&0x80 != 0 {
		return 0, false
	}
	// Every slice still needs frame_num (at least four bits), slice_qp_delta,
	// coded data and rbsp_stop_one_bit. IDRs additionally carry idr_pic_id
	// and both reference marking flags. Even the smallest Go2 picture needs
	// at least nine coded bits (CABAC initialization or CAVLC macroblock types).
	minBits := 4 + 1 + 1 + 1
	if slice[0]&31 == 5 {
		if slice[0]&0x60 == 0 || kind%5 != 2 && kind%5 != 4 {
			return 0, false
		}
		minBits = 4 + 1 + 2 + 1 + 9 + 1
	}
	return id, len(body)*8 >= bit+minBits
}

// hasIDRData rejects an impossible picture size even when a truncated IDR
// has a readable header. An intra macroblock needs a type code in CAVLC.
// In CABAC it needs at least eight binary decisions (or raw PCM samples).
// Each reduces the arithmetic range by at least two, while one input bit
// can restore at most 255. Including the initial nine bits, even one bit
// per 16 macroblocks is a conservative lower bound. Count only slice data,
// never the often much larger SPS, PPS, SEI or filler.
func hasIDRData(frame Frame, header int) bool {
	blocks := ((frame.Width + 15) / 16) * ((frame.Height + 15) / 16)
	need := (blocks + 127) / 128
	data := frame.Data
	for header < len(data) && data[header]&31 == 5 {
		body := data[header+1 : min(len(data), header+1+need+4)]
		end, next, more := camera.H264NextStartCode(body, 0)
		if !more {
			return len(bytes.TrimRight(body, "\x00")) >= need
		}
		need -= len(bytes.TrimRight(body[:end], "\x00"))
		if need <= 0 {
			return true
		}
		header += 1 + next
	}
	return false
}
