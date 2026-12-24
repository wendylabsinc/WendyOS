package mcusource

import (
	"bytes"
	"image"
	"testing"
)

func TestFirstJPEGNonInterleavedRestart(t *testing.T) {
	// Keep the encoder's 4:2:0 header and tables. In separate scans each
	// block is one MCU, so only Y (eight blocks) needs a restart after four.
	header, _, ok := bytes.Cut(retryJPEG(image.NewRGBA(image.Rect(0, 0, 32, 16))), []byte{0xff, 0xda})
	if !ok {
		t.Fatal("missing JPEG scan")
	}
	// Flat gray uses 00 (zero DC difference) then 1010 (EOB) per Y
	// block. Each chroma scan has two blocks of 00 followed by 00.
	picture := append(header,
		0xff, 0xdd, 0, 4, 0, 4, // DRI
		0xff, 0xda, 0, 8, 1, 1, 0, 0, 63, 0,
		0x28, 0xa2, 0x8a, 0xff, 0xd0, 0x28, 0xa2, 0x8a,
		0xff, 0xda, 0, 8, 1, 2, 0x11, 0, 63, 0, 0,
		0xff, 0xda, 0, 8, 1, 3, 0x11, 0, 63, 0, 0,
		0xff, 0xd9)
	if usable, _ := usableFirstJPEG(t.Context(), picture, true); !usable {
		t.Error("rejected a valid restart between groups of four Y blocks")
	}
	missing := bytes.Replace(picture, []byte{0xff, 0xd0}, nil, 1)
	if usable, _ := usableFirstJPEG(t.Context(), missing, true); usable {
		t.Error("accepted a scan missing its required restart marker")
	}
}

func TestFirstJPEGRequiresReferencedQuantizer(t *testing.T) {
	picture := retryJPEG(image.NewRGBA(image.Rect(0, 0, 16, 16)))
	dqt := bytes.Index(picture, []byte{0xff, 0xdb})
	if dqt < 0 || picture[dqt+4] != 0 {
		t.Fatal("expected a luma table")
	}
	picture[dqt+4] = 2 // Valid index, but the luma component still selects table 0.
	if usable, _ := usableFirstJPEG(t.Context(), picture, true); usable {
		t.Fatal("a missing luma table cannot establish readiness")
	}
}

func TestFirstJPEGGrayscaleSampling(t *testing.T) {
	// With one component there is exactly one block per MCU, regardless
	// of the declared sampling factors. The image data stays identical.
	picture := grayRetryJPEG(150, 103)
	sof := bytes.Index(picture, []byte{0xff, 0xc0})
	if sof < 0 {
		t.Fatal("missing grayscale header")
	}
	for _, factors := range []byte{0x22, 0x31, 0x13} {
		picture[sof+11] = factors
		if usable, _ := usableFirstJPEG(t.Context(), picture, true); !usable {
			t.Errorf("rejected grayscale sampling %#x", factors)
		}
		cut := append(bytes.Clone(picture[:len(picture)-13]), 0xff, 0xd9)
		if usable, _ := usableFirstJPEG(t.Context(), cut, true); usable {
			t.Errorf("accepted a truncated scan at sampling %#x", factors)
		}
	}
}

func TestClosedQueueDrainsAvailableJPEG(t *testing.T) {
	q := newLiveFrameQueue([]uint32{1}, nil)
	q.finish()
	wait := q.untilClosed(t.Context())
	if wait.Err() == nil {
		t.Fatal("a closed source can still wait for buffers")
	}
	if usable, _ := verifyFirstJPEG(t.Context(), wait, largeRetryJPEG(), true); !usable {
		t.Error("discarded complete picture with available decode capacity")
	}
}

func TestFirstJPEGOptionalSegments(t *testing.T) {
	// These segments do not change the Huffman-coded samples. A native
	// subscriber reads the dimensions and passes the original bytes on.
	picture, _ := separateScanRetryJPEG(t)
	scan := []byte{0xff, 0xda}
	first := bytes.Index(picture, scan)
	second := bytes.Index(picture[first+2:], scan) + first + 2
	if first < 0 || second <= first+1 {
		t.Fatal("missing component scans")
	}
	// Conditioning table IDs use the full low nibble, including 4–15.
	allTables := []byte{0xff, 0xcc, 0, 66}
	for id := range byte(16) {
		allTables = append(allTables, id, 0x10, 0x10|id, 5)
	}
	lines := []byte{0xff, 0xdc, 0, 4, 0x0b, 0x40} // 2880 lines
	for _, tc := range []struct {
		name    string
		at      int
		segment []byte
		want    bool
	}{
		{"matching line count", second, lines, true},
		{"all conditioning table IDs", second, allTables, true},
		{"unused conditioning tables", second, []byte{0xff, 0xcc, 0, 6, 0, 0x10, 0x10, 5}, true},
		{"different line count", second, []byte{0xff, 0xdc, 0, 4, 0, 1}, false},
		{"premature line count", first, lines, false},
		{"duplicate line count", second, bytes.Repeat(lines, 2), false},
		{"missing table value", second, []byte{0xff, 0xcc, 0, 3, 0}, false},
		{"invalid table", second, []byte{0xff, 0xcc, 0, 4, 0x4a, 0x46}, false},
		{"invalid DC bounds", second, []byte{0xff, 0xcc, 0, 4, 0, 0x12}, false},
		{"invalid AC value", second, []byte{0xff, 0xcc, 0, 4, 0x10, 64}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := bytes.Join([][]byte{picture[:tc.at], tc.segment, picture[tc.at:]}, nil)
			if ok, _ := usableFirstJPEG(t.Context(), data, true); ok != tc.want {
				t.Fatalf("usable = %v, want %v", ok, tc.want)
			}
		})
	}
}
