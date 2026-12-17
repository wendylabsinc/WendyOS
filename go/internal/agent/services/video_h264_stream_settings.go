package services

import "bytes"

// h264StreamSettings follows one Annex B stream before queue loss. A viewer
// can miss an entire redefinition of an existing SPS or PPS ID, even when it
// receives every byte of the IDR that uses it.
type h264StreamSettings struct {
	sets      h264ParameterSets
	published *h264ParameterSets
	nal       []byte // only an unfinished SPS or PPS
	zeros     int
	header    bool // the next byte follows a start code
}

func (s *h264StreamSettings) snapshot() *h264ParameterSets {
	if !s.sets.shared {
		s.sets.shared = true
		sets := s.sets
		s.published = &sets
	}
	return s.published
}

// feed returns the settings at the first slice in this read. A set split
// across the gap is complete by then. Later sets in the same read may
// describe a different picture and must not affect that first slice.
func (s *h264StreamSettings) feed(frame *videoFrame) *h264ParameterSets {
	if frame.auAligned || frame.h264Damaged {
		s.nal, s.zeros, s.header = nil, 0, false
		if frame.h264Damaged {
			if frame.nativeFlags&v4l2BufFlagError == 0 {
				s.sets.insertionPoint(frame.data, false)
			}
			return nil
		}
		s.sets.insertionPoint(frame.data, true)
		return s.snapshot()
	}

	var first *h264ParameterSets
	for data := frame.data; len(data) > 0; data = data[1:] {
		if s.header {
			s.header = false
			switch data[0] & 0x1f {
			case h264NALSPS, h264NALPPS:
				s.nal = append(s.nal, data[0])
			case 1, 2, 3, 4, h264NALIDR:
				if first == nil {
					first = s.snapshot()
				}
			}
			continue
		}
		if len(s.nal) == 0 && s.zeros == 0 {
			// Skip slice payloads without buffering them.
			i := bytes.IndexByte(data, 0)
			if i < 0 {
				break
			}
			data = data[i:]
		}
		b := data[0]
		if b == 1 && s.zeros >= 2 {
			if len(s.nal) > 0 {
				s.sets.observe(s.nal[0]&0x1f, s.nal[:len(s.nal)-s.zeros], true)
				s.nal = s.nal[:0]
			}
			s.header = true
		} else if len(s.nal) > 0 && len(s.nal) < h264ParameterSetCacheBytes+4 {
			// Allow three split start-code zeros and one byte to prove
			// overflow. observe invalidates the old ID for oversized sets.
			s.nal = append(s.nal, b)
		}
		if b == 0 {
			s.zeros = min(s.zeros+1, 3)
		} else {
			s.zeros = 0
		}
	}
	return first
}
