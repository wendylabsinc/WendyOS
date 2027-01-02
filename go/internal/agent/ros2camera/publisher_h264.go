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
	original bool // selected at discovery, no replacement decoder required
	sps, pps map[int]parameterVersions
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

// A delayed keyframe can refer to an earlier definition of the same ID
// while a preview is being checked. Retain at most those two versions
// within the existing per-publisher byte limit.
type parameterSet struct {
	sn   rtps.SequenceNumber
	data []byte
}

type parameterVersions struct{ current, previous parameterSet }

func (v parameterVersions) at(sn rtps.SequenceNumber) []byte {
	if sn == 0 || v.current.sn <= sn {
		return v.current.data
	}
	if v.previous.sn <= sn {
		return v.previous.data
	}
	return nil
}

func (p *h264Probe) remember(sets *map[int]parameterVersions, id int, nal []byte, sn rtps.SequenceNumber) bool {
	v := (*sets)[id]
	// Once an unverified preview fails, earlier setup can replace it.
	// A live stream or an outstanding check still owns its newer IDs.
	older := sn > 0 && sn < v.current.sn && (p.inSync || p.pending != nil || sn <= p.lastSN)
	slot := &v.current
	if older {
		if p.pending == nil || !p.pending.preview || sn < v.previous.sn {
			return true
		}
		slot = &v.previous
	} else {
		p.size -= len(v.previous.data)
		v.previous = parameterSet{}
	}
	if !bytes.Equal(slot.data, nal) {
		size := p.size - len(slot.data)
		if size+len(nal) > camera.H264ParameterSetCacheBytes {
			if !older {
				delete(*sets, id)
				p.size = size
			}
			return false
		}
		slot.data = bytes.Clone(nal)
		p.size = size + len(nal)
	}
	slot.sn = sn
	if *sets == nil {
		*sets = make(map[int]parameterVersions)
	}
	(*sets)[id] = v
	return true
}

// Release the losing version. A rejected preview must not override
// a delayed, intact definition.
func (p *h264Probe) finishPreview(sn rtps.SequenceNumber, accepted bool) {
	if sn == 0 {
		return
	}
	for _, sets := range []map[int]parameterVersions{p.sps, p.pps} {
		for id, v := range sets {
			if v.current.sn == sn && v.previous.data != nil {
				if !accepted {
					v.current, v.previous = v.previous, v.current
				}
				p.size -= len(v.previous.data)
				sets[id] = parameterVersions{current: v.current}
			}
		}
	}
}

// accessUnit groups split settings with their picture. Start each
// subscription at an independent picture, including after a viewer returns.
func (p *h264Probe) accessUnit(data []byte, sn rtps.SequenceNumber, settingsOnly bool) ([]byte, error) {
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
		if settingsOnly && kind >= 1 && kind <= 5 {
			return nil, nil
		}
		switch kind {
		case 1, 2:
			if !p.inSync && p.pending == nil {
				return nil, nil
			}
			id, valid := h264PicturePPS(data[h:])
			if !valid || p.pps[id].at(sn) == nil {
				return nil, errors.New("invalid dependent H.264 slice")
			}
			return data, nil
		case 5:
			id, valid := h264PicturePPS(data[h:])
			if !valid {
				return nil, errors.New("invalid H.264 replacement slice")
			}
			pps := p.pps[id].at(sn)
			ref, valid := camera.H264ReferencedSPS(pps)
			sps := p.sps[ref].at(sn)
			if !valid || sps == nil {
				return nil, nil
			}
			if ref == lastSPS && inline[id] {
				return data, nil
			}
			// Keep any access unit delimiter first. SEI can depend on
			// the SPS, so put the settings ahead of it and the picture.
			start := []byte{0, 0, 0, 1}
			if len(data)+len(sps)+len(pps)+2*len(start) > maxBytes {
				return nil, errors.New("oversized H.264 replacement with settings")
			}
			return bytes.Join([][]byte{data[:insert], start, sps, start, pps, data[insert:]}, nil), nil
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
			if !valid || len(nal) < 6 || nal[0]&0x80 != 0 || nal[0]&0x60 == 0 || !p.remember(&p.sps, id, nal, sn) {
				return nil, errors.New("invalid H.264 sequence parameter set")
			}
			lastSPS, insert = id, next
			clear(inline[:])
		case 8:
			// The shortest PPS has 16 syntax bits plus rbsp_stop_one_bit.
			id, valid := camera.H264PPSID(nal)
			if !valid || len(nal) < 4 || nal[0]&0x80 != 0 || nal[0]&0x60 == 0 || !p.remember(&p.pps, id, nal, sn) {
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
