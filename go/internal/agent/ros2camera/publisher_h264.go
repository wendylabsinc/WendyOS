package ros2camera

import (
	"bytes"
	"errors"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/camera"
	"github.com/wendylabsinc/wendy/go/internal/rtps"
)

type h264Decoder func([]byte) bool

var systemH264Decoder = sync.OnceValue(openH264Decoder)

// One probe belongs to one subscription. Never use a previous publisher's
// parameter sets, even if the new encoder uses the same IDs.
type h264Probe struct {
	sps, pps map[int][]byte
	size     int
	inSync   bool
	pending  *h264Pending
	lastSN   rtps.SequenceNumber
}

// A fragmented sample may finish late, or a full lease queue can lose
// one before the manager sees it. Count settings as well as pictures.
// Never append a late reference to a newer stream.
func (p *h264Probe) acceptSequence(sn rtps.SequenceNumber) bool {
	last := &p.lastSN
	if p.pending != nil {
		last = &p.pending.lastSN
	}
	if sn > 0 && *last > 0 {
		if sn <= *last {
			return false
		}
		if sn != *last+1 {
			p.inSync = false
			if p.pending != nil {
				p.pending.lost = true
			}
		}
	}
	// While looking for a keyframe, a small dependent picture can
	// finish before that earlier fragmented keyframe. Discarding the
	// dependent picture must not make the keyframe look stale.
	// Once a gap breaks the pending chain, a later dependent picture
	// cannot advance the sequence past an unfinished keyframe.
	if p.inSync || (p.pending != nil && !p.pending.lost) {
		*last = sn
	}
	return true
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

// accessUnit groups split settings with their picture. Start each
// subscription at an independent picture, including after a viewer returns.
func (p *h264Probe) accessUnit(frame Frame) ([]byte, error) {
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
		case 1, 2:
			if !p.inSync && p.pending == nil {
				return nil, nil
			}
			id, valid := h264PicturePPS(data[h:])
			if !valid || p.pps[id] == nil {
				return nil, errors.New("invalid dependent H.264 slice")
			}
			return data, nil
		case 5:
			id, valid := h264PicturePPS(data[h:])
			if !valid {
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

// Only route the slice to its settings here. Header length and slice size
// cannot establish whether an independent player can decode the picture.
func h264PicturePPS(slice []byte) (int, bool) {
	body := slice[1:min(len(slice), 1+4+4)]
	if end, _, ok := camera.H264NextStartCode(body, 0); ok {
		body = body[:end]
	}
	kind, id, bit, ok := camera.H264SliceHeader(body)
	// Even the shortest slice still needs frame_num (at least four
	// bits), slice_qp_delta, coded data and the RBSP stop bit.
	if !ok || slice[0]&0x80 != 0 || len(body)*8-bit < 4+1+1+1 {
		return 0, false
	}
	if slice[0]&31 == 5 && (slice[0]&0x60 == 0 || kind%5 != 2 && kind%5 != 4) {
		return 0, false
	}
	return id, true
}

// A reference picture may be queued directly behind the keyframe on the
// DDS lease. Retain one until the keyframe has been checked. If more are
// lost, no further dependent pictures are safe until the next keyframe.
type h264Pending struct {
	preview         bool
	firstSN, lastSN rtps.SequenceNumber
	fallback        bool
	discarded       bool
	next            Frame
	at              time.Time
	bytes           int
	lost            bool
}

func isKeyframe(frame Frame) bool {
	h, ok := camera.H264FirstSlice(frame.Data)
	return ok && frame.Data[h]&31 == 5
}

// Caller holds pumpMu. The reference shares the manager's validation budget.
func (m *Manager) holdReference(p *h264Pending, frame Frame, err error, now time.Time, size int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p.lost || p.discarded {
		return
	}
	if err != nil || p.bytes != 0 || frame.Codec != CodecH264 {
		p.lost = true
		return
	}
	// Never pass a second keyframe through without its own check.
	h, ok := camera.H264FirstSlice(frame.Data)
	if !ok || frame.Data[h]&31 == 5 {
		p.lost = true
		return
	}
	if !m.canReserveProbeLocked(size, p.preview) {
		p.lost = true
		return
	}
	m.probeBytes += size
	p.next, p.at, p.bytes = frame, now, size
}
