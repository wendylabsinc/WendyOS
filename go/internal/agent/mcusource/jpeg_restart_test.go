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
