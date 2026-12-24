package camera

import (
	"context"
	"encoding/binary"
	"math/bits"
)

// JPEGScanBufferBytes bounds the scratch space for progressive refinement.
// Each of at most four components needs one 64-bit mask per 8x8 block.
// Only single-component AC scans use masks, so there are no padded edge
// blocks. The caller limits both dimensions to 8192 before reserving space.
func JPEGScanBufferBytes(width, height int) int64 {
	return 4 * 8 * int64((width+7)/8) * int64((height+7)/8)
}

// JPEGScanDimensions reads the dimensions of a Huffman-coded frame
// whose sampling layout image/jpeg does not support. The caller must
// still check every scan before using the picture.
func JPEGScanDimensions(data []byte) (width, height int) {
	var v scanVerifier
	var sawScan, unsupportedHeader bool
	_, ok := jpegFrameInBuffer(data, func(marker byte, h, _ []byte) {
		switch marker {
		case jpegStartOfScan:
			sawScan = true
		case jpegArithmeticConditioning, jpegNumberOfLines:
			// This fallback is for sampling layouts only. If DecodeConfig
			// failed on an optional header, the native feed cannot read the
			// dimensions either. Later segments do not affect that check.
			if !sawScan {
				unsupportedHeader = true
			}
		case jpegBaseline, jpegExtended, jpegProgressive:
			if v.frame(marker, h) && (v.count == 1 || v.count == 3) {
				width, height = v.width, v.height
			}
		}
	})
	if !ok || unsupportedHeader {
		return 0, 0
	}
	return width, height
}

// JPEGScansComplete checks a Huffman-coded picture too large to render
// during startup. An end marker can arrive in the middle of any scan.
// Walk the coded blocks (JPEG Annexes F and G) without reconstructing
// pixels or coefficient values. This checks completeness, not fidelity.
func JPEGScansComplete(ctx context.Context, frame, defaultHuffman []byte) bool {
	var v scanVerifier
	for len(defaultHuffman) > 0 {
		if len(defaultHuffman) < 4 || defaultHuffman[0] != 0xff || defaultHuffman[1] != jpegHuffmanTables {
			return false
		}
		end := 2 + int(binary.BigEndian.Uint16(defaultHuffman[2:]))
		if end < 4 || end > len(defaultHuffman) || !v.tables(defaultHuffman[4:end]) {
			return false
		}
		defaultHuffman = defaultHuffman[end:]
	}
	valid := true
	var scans int
	var haveLines bool
	_, framed := jpegFrameInBuffer(frame, func(marker byte, header, coded []byte) {
		if !valid || ctx.Err() != nil {
			return
		}
		switch marker {
		case jpegBaseline, jpegExtended, jpegProgressive:
			valid = v.frame(marker, header)
		case jpegQuantizationTables:
			valid = v.quantizers.parse(header)
		case jpegHuffmanTables:
			valid = v.tables(header)
		case jpegRestartInterval:
			valid = len(header) == 2
			if valid {
				v.interval = int(binary.BigEndian.Uint16(header))
			}
		case jpegNumberOfLines:
			// A repeated height after the first scan must agree with SOF.
			valid = scans == 1 && !haveLines && len(header) == 2 && int(binary.BigEndian.Uint16(header)) == v.height
			haveLines = true
		case jpegArithmeticConditioning:
			valid = validConditioning(header)
		case jpegStartOfScan:
			scans++
			valid = v.scan(ctx, header, coded)
		}
	})
	if !valid || !framed || ctx.Err() != nil || v.count == 0 {
		return false
	}
	for i := range v.count {
		if v.planes[i].precision[0] == 0 {
			return false
		}
	}
	return true
}

// Huffman scans ignore arithmetic conditioning tables. Still validate
// their selectors and values so a damaged segment cannot pose as one.
func validConditioning(data []byte) bool {
	if len(data) == 0 || len(data)%2 != 0 {
		return false
	}
	for len(data) > 0 {
		// The low four bits select one of sixteen tables.
		class, value := data[0]>>4, data[1]
		switch class {
		case 0: // DC table, lower and upper bounds
			if value&15 > value>>4 {
				return false
			}
		case 1: // AC table, spectral split
			if value == 0 || value > 63 {
				return false
			}
		default:
			return false
		}
		data = data[2:]
	}
	return true
}

type scanVerifier struct {
	width, height, maxH, maxV int
	count, interval           int
	mode                      byte
	sof                       []byte
	planes                    [4]scanPlane
	quantizers                jpegQuantizers
	huffman                   [2][4]scanTable
}

type scanPlane struct {
	id        byte
	h, v      int
	precision [64]byte // lowest transmitted bit + 1, zero for unseen coefficients
	nonzero   []uint64
}

func (v *scanVerifier) frame(mode byte, h []byte) bool {
	if v.count != 0 || len(h) < 6 || h[0] != 8 || len(h) != 6+3*int(h[5]) || h[5] == 0 || h[5] > 4 {
		return false
	}
	v.count, v.mode, v.sof = int(h[5]), mode, h
	v.width, v.height = int(binary.BigEndian.Uint16(h[3:])), int(binary.BigEndian.Uint16(h[1:]))
	if v.width == 0 || v.height == 0 || v.width > 8192 || v.height > 8192 {
		return false
	}
	for i := range v.count {
		p := &v.planes[i]
		factors := h[7+3*i]
		p.id, p.h, p.v = h[6+3*i], int(factors>>4), int(factors&15)
		if p.h < 1 || p.h > 4 || p.v < 1 || p.v > 4 {
			return false
		}
		if v.count == 1 {
			p.h, p.v = 1, 1
		}
		v.maxH = max(v.maxH, p.h)
		v.maxV = max(v.maxV, p.v)
	}
	return true
}

type jpegQuantizers [4]bool

// A DQT segment defines one or more tables of 64 nonzero entries.
func (q *jpegQuantizers) parse(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	for len(data) > 0 {
		precision, id := data[0]>>4, data[0]&15
		step := 1 + int(precision)
		end := 1 + 64*step
		if precision > 1 || id > 3 || len(data) < end {
			return false
		}
		for i := 1; i < end; i += step {
			if data[i] == 0 && (step == 1 || data[i+1] == 0) {
				return false
			}
		}
		q[id] = true
		data = data[end:]
	}
	return true
}

// components returns the set of frame components in a scan, or zero
// for an invalid header. A table may follow the frame header, so check
// only the components selected by this scan.
func (q *jpegQuantizers) components(sof, sos []byte) byte {
	if len(sof) < 6 || sof[5] > 4 || len(sof) != 6+3*int(sof[5]) ||
		len(sos) < 6 || sos[0] > sof[5] || len(sos) != 4+2*int(sos[0]) {
		return 0
	}
	var mask byte
	for i := range int(sos[0]) {
		var bit byte
		for j := range int(sof[5]) {
			if sof[6+3*j] == sos[1+2*i] {
				id := sof[8+3*j]
				if id < 4 && q[id] {
					bit = 1 << j
				}
				break
			}
		}
		if bit == 0 || mask&bit != 0 {
			return 0
		}
		mask |= bit
	}
	return mask
}

// Codes of each length form one contiguous interval. Their values follow
// the sixteen counts in the same order, with no lookup-table allocation.
type scanTable struct {
	limit, offset [16]int
	values        []byte
}

func (v *scanVerifier) tables(data []byte) bool {
	for len(data) > 0 {
		if len(data) < 17 || data[0]>>4 > 1 || data[0]&15 > 3 {
			return false
		}
		t := &v.huffman[data[0]>>4][data[0]&15]
		code, n := 0, 0
		for i, c := range data[1:17] {
			t.offset[i] = n - code
			n += int(c)
			code += int(c)
			if code > 1<<(i+1) {
				return false
			}
			t.limit[i] = code
			code *= 2
		}
		if n == 0 || n > 256 || 17+n > len(data) {
			return false
		}
		t.values, data = data[17:17+n], data[17+n:]
	}
	return true
}

type scanBits struct {
	data      []byte
	word      uint32
	left, eob int
}

// Read at most 16 bits. FF 00 encodes a literal FF in compressed data.
func (b *scanBits) read(n int) int {
	for b.left < n {
		if len(b.data) == 0 {
			return -1
		}
		c := b.data[0]
		b.data = b.data[1:]
		if c == 0xff {
			if len(b.data) == 0 || b.data[0] != 0 {
				return -1
			}
			b.data = b.data[1:]
		}
		b.word = b.word<<8 | uint32(c)
		b.left += 8
	}
	b.left -= n
	return int(b.word >> b.left & (1<<n - 1))
}

func (b *scanBits) symbol(t *scanTable) int {
	code := 0
	for i := range t.limit {
		bit := b.read(1)
		if bit < 0 {
			return -1
		}
		code = 2*code + bit
		if code < t.limit[i] {
			return int(t.values[t.offset[i]+code])
		}
	}
	return -1
}

func (b *scanBits) restart(index int) bool {
	for len(b.data) > 1 && b.data[0] == 0xff && b.data[1] == 0xff {
		b.data = b.data[1:]
	}
	if b.eob != 0 || len(b.data) < 2 || b.data[0] != 0xff || b.data[1] != jpegFirstRestart+byte(index%8) {
		return false
	}
	b.left = 0
	b.data = b.data[2:]
	return true
}

type scanPart struct {
	plane  *scanPlane
	dc, ac *scanTable
	blocks int
}

func (v *scanVerifier) scan(ctx context.Context, h, coded []byte) bool {
	if v.quantizers.components(v.sof, h) == 0 {
		return false
	}
	n := int(h[0])
	start, end, high, low := 0, 63, byte(0), byte(0)
	if v.mode == jpegProgressive {
		start, end = int(h[len(h)-3]), int(h[len(h)-2])
		high, low = h[len(h)-1]>>4, h[len(h)-1]&15
		if start > end || end > 63 || (start == 0 && end != 0) || (start > 0 && n != 1) || (high != 0 && high != low+1) {
			return false
		}
	}
	// Interleaved scans include the padded blocks of each MCU. With
	// only one component, the scan contains one block per MCU.
	units := ceilBlocks(v.width, v.maxH) * ceilBlocks(v.height, v.maxV)
	var parts [4]scanPart
	for i := range n {
		part := &parts[i]
		for j := range v.count {
			if v.planes[j].id == h[1+2*i] {
				part.plane = &v.planes[j]
			}
		}
		p := part.plane
		t := h[2+2*i]
		if p == nil || t>>4 > 3 || t&15 > 3 {
			return false
		}
		part.dc, part.ac = &v.huffman[0][t>>4], &v.huffman[1][t&15]
		part.blocks = p.h * p.v
		if n == 1 {
			units = ceilBlocks(v.width*p.h, v.maxH) * ceilBlocks(v.height*p.v, v.maxV)
			part.blocks = 1
		}
		for k := start; k <= end; k++ {
			if (high == 0 && p.precision[k] != 0) || (high != 0 && p.precision[k] != high+1) {
				return false
			}
			p.precision[k] = low + 1
		}
	}
	b := scanBits{data: coded}
	for unit := range units {
		if unit%1024 == 0 && ctx.Err() != nil {
			return false
		}
		if v.interval > 0 && unit != 0 && unit%v.interval == 0 && !b.restart(unit/v.interval-1) {
			return false
		}
		for i := range n {
			part := &parts[i]
			for range part.blocks {
				if start == 0 {
					size := 1
					if high == 0 {
						size = b.symbol(part.dc)
					}
					if size < 0 || size > 16 || b.read(size) < 0 {
						return false
					}
				}
				if end > 0 && !b.ac(part, unit, units, max(start, 1), end, high != 0, v.mode == jpegProgressive) {
					return false
				}
			}
		}
	}
	// Fill bytes before the next marker are legal after a complete scan.
	for _, c := range b.data {
		if c != jpegMarkerPrefix {
			return false
		}
	}
	return b.eob == 0
}

func ceilBlocks(span, sampling int) int {
	return (span + 8*sampling - 1) / (8 * sampling)
}

// A refinement scan spends one correction bit on each coefficient that
// was already nonzero. Its zero runs skip only the remaining positions.
func (b *scanBits) ac(p *scanPart, unit, units, k, end int, refine, progressive bool) bool {
	var mask uint64
	if p.plane.nonzero != nil {
		mask = p.plane.nonzero[unit]
	}
	for k <= end {
		if b.eob > 0 {
			b.eob--
			if refine {
				count := bits.OnesCount64((mask & (^uint64(0) >> (63 - end))) >> k)
				for count > 0 {
					if b.read(min(count, 16)) < 0 {
						return false
					}
					count -= 16
				}
			}
			break
		}
		s := b.symbol(p.ac)
		if s < 0 {
			return false
		}
		run, size := s>>4, s&15
		if size == 0 && run != 15 {
			if !progressive && run != 0 {
				return false
			}
			extra := b.read(run)
			if extra < 0 {
				return false
			}
			b.eob = (1 << run) + extra
			continue
		}
		if (refine && size > 1) || b.read(size) < 0 {
			return false
		}
		if refine {
			for k <= end {
				if mask&(1<<k) != 0 {
					if b.read(1) < 0 {
						return false
					}
				} else if run > 0 {
					run--
				} else {
					break
				}
				k++
			}
		} else {
			k += run
		}
		if k > end {
			return false
		}
		if size != 0 {
			mask |= 1 << k
		}
		k++
	}
	if progressive && mask != 0 {
		if p.plane.nonzero == nil {
			p.plane.nonzero = make([]uint64, units)
		}
		p.plane.nonzero[unit] = mask
	}
	return true
}
