package camera

import "bytes"

// What the frame gate tells apart in the byte after an FF: the markers it
// acts on, and the zero that makes the FF before it a byte of entropy-coded
// data.
const (
	jpegMarkerPrefix           = 0xFF
	jpegStuffedFF              = 0x00
	jpegTemporary              = 0x01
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
	return jpegFrameInBuffer(buffer, false)
}

// HasJPEGScanData checks a header-validated MJPEG frame before handing a
// stream to a new publisher. Require a complete image and nonempty scans.
// UVC cameras may omit default Huffman tables, so do not decode pixels.
func HasJPEGScanData(buffer []byte) bool {
	_, ok := jpegFrameInBuffer(buffer, true)
	return ok
}

func jpegFrameInBuffer(buffer []byte, requireData bool) ([]byte, bool) {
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
		case marker == jpegEndOfImage || marker == jpegStartOfImage || marker == jpegTemporary ||
			(marker >= jpegFirstRestart && marker <= jpegLastRestart):
			at += 2
		default:
			if at+2+jpegSegmentLengthBytes > len(buffer) {
				return nil, false
			}
			length := int(buffer[at+2])<<8 | int(buffer[at+3])
			if length < jpegSegmentLengthBytes || at+2+length > len(buffer) {
				return nil, false
			}
			if marker != jpegStartOfScan {
				at += 2 + length
				continue
			}
			if requireData {
				// SOS includes the length, a component count, two bytes
				// per component and three scan parameters.
				if length < 8 || length > 14 || length != 6+2*int(buffer[at+4]) {
					return nil, false
				}
			}
			scans++
			var hasData bool
			at, hasData = jpegScanEnd(buffer, at+2+length)
			if requireData && !hasData {
				return nil, false
			}
		}
	}
	return nil, false
}

// jpegScanEnd returns where the entropy-coded data starting at from ends: at
// the first marker that can follow a scan, or at the end of the buffer when
// the scan is cut short. A start marker in a scan is another image begun
// before this one ended, which is a cut too.
func jpegScanEnd(buffer []byte, from int) (end int, hasData bool) {
	for at := from; at+1 < len(buffer); {
		// Skip ordinary data in bulk, but avoid a search per byte on
		// long runs of fill, stuffed bytes or restart markers.
		if buffer[at] != jpegMarkerPrefix {
			next := bytes.IndexByte(buffer[at:], jpegMarkerPrefix)
			if next < 0 || at+next+1 >= len(buffer) {
				break
			}
			at += next
			hasData = true
		}
		switch following := buffer[at+1]; {
		case following == jpegMarkerPrefix:
			at++
		case following == jpegStuffedFF:
			hasData = true
			at += 2
		case following == jpegStartOfImage:
			return len(buffer), false
		case jpegMarkerEndsScan(following):
			return at, hasData
		default:
			at += 2
		}
	}
	return len(buffer), false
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
