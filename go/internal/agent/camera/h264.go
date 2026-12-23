package camera

// H264ParameterSetCacheBytes limits decoder settings retained per stream.
const H264ParameterSetCacheBytes = 64 << 10

// H264NextNAL finds the next NAL unit of an Annex-B payload at or after from.
// start is the offset of its start code, three bytes or four, and header that
// of the NAL header byte behind it; a start code with nothing after it is not
// a unit. The unit runs to the start of the following one, or to the end of
// the payload.
func H264NextNAL(payload []byte, from int) (start, header int, ok bool) {
	start, header, ok = H264NextStartCode(payload, from)
	if !ok || header == len(payload) {
		return 0, 0, false
	}
	return start, header, true
}

// H264NextStartCode locates a three- or four-byte start code.
// A start code terminates the preceding NAL even if the next header is lost.
func H264NextStartCode(payload []byte, from int) (start, header int, ok bool) {
	for i := from; i+3 <= len(payload); i++ {
		if payload[i] == 0 && payload[i+1] == 0 && payload[i+2] == 1 {
			return i, i + 3, true
		}
		if i+4 <= len(payload) && payload[i] == 0 && payload[i+1] == 0 && payload[i+2] == 0 && payload[i+3] == 1 {
			return i, i + 4, true
		}
	}
	return 0, 0, false
}

// H264FirstSlice finds the header byte of an access unit's first coded slice.
// An access unit without one holds no picture: parameter sets, a delimiter or
// SEI alone.
func H264FirstSlice(au []byte) (header int, found bool) {
	for _, header, ok := H264NextNAL(au, 0); ok; _, header, ok = H264NextNAL(au, header+1) {
		switch au[header] & 0x1f {
		case 1, 2, 5:
			return header, true
		}
	}
	return 0, false
}

// H264ExpGolomb reads one unsigned Exp-Golomb code of body, starting at bit,
// and returns the bit behind it. The bits are read as they lie: the fields read
// this way sit directly behind a NAL header and are too short to hold an
// emulation prevention byte, which needs two zero bytes ahead of it.
func H264ExpGolomb(body []byte, bit int) (value, next int, ok bool) {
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

// H264SliceHeader reads the first three fields of the first slice in a
// picture. The returned bit offset follows pic_parameter_set_id.
func H264SliceHeader(body []byte) (sliceType, ppsID, bit int, ok bool) {
	if len(body) == 0 || body[0]&0x80 == 0 { // first_mb_in_slice must be zero
		return 0, 0, 0, false
	}
	sliceType, bit, ok = H264ExpGolomb(body, 1)
	if !ok || sliceType > 9 {
		return 0, 0, 0, false
	}
	ppsID, bit, ok = H264ExpGolomb(body, bit)
	return sliceType, ppsID, bit, ok && ppsID <= 255
}

// H264PPSID reads pic_parameter_set_id, the first field of a PPS NAL unit.
func H264PPSID(nal []byte) (id int, ok bool) {
	if len(nal) < 2 {
		return 0, false
	}
	id, _, ok = H264ExpGolomb(nal[1:], 0)
	if !ok || id > 255 {
		return 0, false
	}
	return id, true
}

// H264SPSID reads seq_parameter_set_id from an SPS NAL unit.
func H264SPSID(sps []byte) (int, bool) {
	// Skip the NAL header, profile, constraint flags and level.
	if len(sps) < 5 {
		return 0, false
	}
	id, _, ok := H264ExpGolomb(sps[4:], 0)
	return id, ok && id <= 31
}

// H264ReferencedSPS reads the sequence ID referenced by a PPS NAL unit.
func H264ReferencedSPS(pps []byte) (int, bool) {
	if len(pps) < 2 {
		return 0, false
	}
	_, bit, ok := H264ExpGolomb(pps[1:], 0)
	if !ok {
		return 0, false
	}
	ref, _, ok := H264ExpGolomb(pps[1:], bit)
	return ref, ok && ref <= 31
}
