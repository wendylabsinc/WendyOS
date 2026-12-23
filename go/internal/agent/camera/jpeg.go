package camera

import (
	"bytes"
	"image"
	"image/color"
)

// What the frame gate tells apart in the byte after an FF: the markers it
// acts on, and the zero that makes the FF before it a byte of entropy-coded
// data.
const (
	jpegMarkerPrefix           = 0xFF
	jpegStuffedFF              = 0x00
	jpegTemporary              = 0x01
	jpegBaseline               = 0xC0
	jpegExtended               = 0xC1
	jpegProgressive            = 0xC2
	jpegHuffmanTables          = 0xC4
	jpegArithmeticConditioning = 0xCC
	jpegFirstRestart           = 0xD0
	jpegLastRestart            = 0xD7
	jpegStartOfImage           = 0xD8
	jpegEndOfImage             = 0xD9
	jpegStartOfScan            = 0xDA
	jpegQuantizationTables     = 0xDB
	jpegNumberOfLines          = 0xDC
	jpegRestartInterval        = 0xDD
	jpegFirstApplication       = 0xE0
	jpegApplication14          = 0xEE
	jpegLastApplication        = 0xEF
	jpegComment                = 0xFE
	jpegSegmentLengthBytes     = 2
)

// jpegMarkerEndsScan reports the markers that can follow the entropy-coded
// data of a scan: the end of the image, a further scan, and the segments
// allowed between scans.
func jpegMarkerEndsScan(marker byte) bool {
	switch marker {
	case jpegEndOfImage, jpegStartOfScan, jpegHuffmanTables, jpegArithmeticConditioning,
		jpegQuantizationTables, jpegNumberOfLines, jpegRestartInterval, jpegComment:
		return true
	}
	return marker >= jpegFirstApplication && marker <= jpegLastApplication
}

// JPEGFrameInBuffer returns the one whole JPEG image a capture buffer starts
// with. Webcams follow the end marker with zeros, FF bytes or vendor data,
// which are left out.
//
// The gate is there to catch a frame cut short, so the end of the image is
// found by reading it, not by searching for an end marker: an application
// segment may hold a thumbnail, a whole image with an end marker of its own.
// Segments are stepped over by their lengths, and the image ends at the end
// marker that follows a scan. It is not there to judge headers: bytes between
// segments that are no marker, a repeated start marker and an end marker
// before any scan are stepped over, and an FF in a scan that no legal marker
// follows is data. A segment whose length is under two or runs past the
// buffer is a cut or not an image.
func JPEGFrameInBuffer(buffer []byte) (frame []byte, ok bool) {
	return jpegFrameInBuffer(buffer, nil)
}

// JPEGFrameForDecode also bounds the image buffers used by image/jpeg for
// this frame. cfg must come from jpeg.DecodeConfig on the same buffer.
// Separate component scans with restart intervals need a block-based
// check because image/jpeg counts restarts in interleaved MCU units.
func JPEGFrameForDecode(buffer []byte, cfg image.Config) (frame []byte, decodeBytes int64, separateRestarts bool) {
	var frameHeaders, scanBytes int
	var sof []byte
	var tables jpegQuantizers
	var initial byte
	var progressive, lateColor, badScan, restarts bool
	frame, ok := jpegFrameInBuffer(buffer, func(marker byte, data, coded []byte) {
		switch marker {
		case jpegBaseline, jpegExtended, jpegProgressive:
			frameHeaders++
			sof = data
			progressive = marker == jpegProgressive
		case jpegQuantizationTables:
			if !tables.parse(data) {
				badScan = true
			}
		case jpegRestartInterval:
			if len(data) != 2 {
				badScan = true
				return
			}
			restarts = data[0] != 0 || data[1] != 0
		case jpegStartOfScan:
			// The decoder can silently use zeros for an undefined table.
			mask := tables.components(sof, data)
			if mask == 0 {
				badScan = true
				return
			}
			// A decoder can also silently fill an omitted color plane.
			// Require initial DC data for each component. Refinements or
			// AC scans alone do not supply the missing base values.
			if !progressive || (data[len(data)-3] == 0 && data[len(data)-1]>>4 == 0) {
				if initial&mask != 0 {
					badScan = true
				}
				initial |= mask
			}
			if restarts && data[0] == 1 && sof[5] > 1 {
				separateRestarts = true
			}
			scanBytes += len(coded)
		case jpegFirstApplication, jpegApplication14:
			// DecodeConfig can return at SOF. A later APP0 or APP14
			// segment can still trigger conversion to RGB.
			lateColor = frameHeaders > 0
		}
	})
	// Even a constant Huffman-coded picture needs at least one DC bit
	// per full-resolution 8x8 block. Headers and thumbnails do not count.
	// This rejects impossibly short scans without claiming a full decode.
	blocks := ((cfg.Width + 7) / 8) * ((cfg.Height + 7) / 8)
	if !ok || frameHeaders != 1 || badScan || len(sof) < 6 || initial != (1<<sof[5])-1 || scanBytes < (blocks+7)/8 {
		return nil, 0, false
	}
	// Pad to complete MCUs, at most four 8x8 blocks per axis. The two
	// chroma planes may each have fewer samples than the luma plane.
	mcuWidth, mcuHeight, divisor := jpegChromaLayout(sof)
	padded := func(n, unit int) int64 { return int64((n + unit - 1) / unit * unit) }
	pixels := padded(cfg.Width, mcuWidth) * padded(cfg.Height, mcuHeight)
	samples := pixels + 2*pixels/divisor
	switch cfg.ColorModel {
	case color.GrayModel:
		samples = pixels
	case color.CMYKModel:
		samples = 4 * pixels
	}
	// Progressive scans also retain one int32 coefficient per sample.
	decodeBytes = samples
	if progressive {
		decodeBytes += 4 * samples
	}
	if cfg.ColorModel == color.RGBAModel || cfg.ColorModel == color.CMYKModel || lateColor {
		decodeBytes += 4 * pixels
	}
	return frame, decodeBytes, separateRestarts
}

// image/jpeg stores nonstandard layouts in full-resolution planes. Only
// discount chroma for the six standard ratios with equal Cb and Cr factors.
func jpegChromaLayout(sof []byte) (mcuWidth, mcuHeight int, divisor int64) {
	// After the six-byte SOF prefix, each component has an identifier,
	// packed horizontal and vertical sampling factors, and a table ID.
	if len(sof) == 6+3*3 && sof[5] == 3 && sof[10] == sof[13] {
		yh, yv := int(sof[7]>>4), int(sof[7]&15)
		ch, cv := int(sof[10]>>4), int(sof[10]&15)
		if ch > 0 && cv > 0 && yh%ch == 0 && yv%cv == 0 {
			h, v := yh/ch, yv/cv
			switch h<<4 | v {
			case 0x11, 0x12, 0x21, 0x22, 0x41, 0x42:
				return 8 * yh, 8 * yv, int64(h * v)
			}
		}
	}
	return 32, 32, 1
}

// Only the decode checks require a Huffman-coded image. An unsupported
// marker can also cause DecodeConfig to fail with UnsupportedError, just
// like a valid sampling layout. Never skip it as camera metadata.
func jpegDecodeSegment(marker byte) bool {
	switch marker {
	case jpegBaseline, jpegExtended, jpegProgressive, jpegHuffmanTables,
		jpegQuantizationTables, jpegRestartInterval, jpegStartOfScan, jpegComment:
		return true
	}
	return marker >= jpegFirstApplication && marker <= jpegLastApplication
}

func jpegFrameInBuffer(buffer []byte, segment func(byte, []byte, []byte)) (frame []byte, ok bool) {
	if len(buffer) < 2 || buffer[0] != jpegMarkerPrefix || buffer[1] != jpegStartOfImage {
		return nil, false
	}
	scans := 0
	for at := 2; at+1 < len(buffer); {
		if buffer[at] != jpegMarkerPrefix {
			at++
			continue
		}
		marker := buffer[at+1]
		switch {
		case marker == jpegMarkerPrefix || marker == jpegStuffedFF:
			at++
		case marker == jpegEndOfImage && scans > 0:
			return buffer[:at+2], true
		case marker >= jpegFirstRestart && marker <= jpegLastRestart:
			at += 2
		case segment != nil && !jpegDecodeSegment(marker):
			return nil, false
		case marker == jpegEndOfImage || marker == jpegStartOfImage || marker == jpegTemporary:
			at += 2
		default:
			if at+2+jpegSegmentLengthBytes > len(buffer) {
				return nil, false
			}
			length := int(buffer[at+2])<<8 | int(buffer[at+3])
			if length < jpegSegmentLengthBytes || at+2+length > len(buffer) {
				return nil, false
			}
			start := at + 2 + jpegSegmentLengthBytes
			at += 2 + length
			header := buffer[start:at]
			var coded []byte
			if marker == jpegStartOfScan {
				scans++
				end := jpegScanEnd(buffer, at)
				coded = buffer[at:end]
				at = end
			}
			if segment != nil {
				segment(marker, header, coded)
			}
		}
	}
	return nil, false
}

// jpegScanEnd returns where the entropy-coded data starting at from ends: at
// the first marker that can follow a scan, or at the end of the buffer when
// the scan is cut short. A start marker in a scan is another image begun
// before this one ended, which is a cut too.
func jpegScanEnd(buffer []byte, from int) int {
	for at := from; ; {
		next := bytes.IndexByte(buffer[at:], jpegMarkerPrefix)
		if next < 0 || at+next+1 >= len(buffer) {
			return len(buffer)
		}
		at += next
		switch following := buffer[at+1]; {
		case following == jpegMarkerPrefix:
			at++
		case following == jpegStartOfImage:
			return len(buffer)
		case jpegMarkerEndsScan(following):
			return at
		default:
			at += 2
		}
	}
}

// JPEGImageFollows reports that the bytes after a frame taken from buffer,
// past any zero or FF padding, are a whole image of their own.
func JPEGImageFollows(buffer, frame []byte) bool {
	at := len(frame)
	for at+1 < len(buffer) && (buffer[at] == 0x00 || (buffer[at] == jpegMarkerPrefix && buffer[at+1] != jpegStartOfImage)) {
		at++
	}
	_, whole := JPEGFrameInBuffer(buffer[at:])
	return whole
}
