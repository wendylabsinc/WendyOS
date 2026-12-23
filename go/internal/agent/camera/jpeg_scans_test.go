package camera

import (
	"bytes"
	"image/jpeg"
	"testing"
)

func TestJPEGScansComplete(t *testing.T) {
	// Sixteen grayscale blocks with a unit quantization table. Give DC
	// category zero the code 0. The AC codes are 0 (one-bit coefficient),
	// 10 (end of block) and 110 (end of block run with four extra bits).
	frame := []byte{0xff, jpegStartOfImage, 0xff, jpegQuantizationTables, 0, 67, 0}
	frame = append(frame, bytes.Repeat([]byte{1}, 64)...)
	frame = append(frame, 0xff, jpegProgressive, 0, 11, 8, 0, 8, 0, 128, 1, 1, 0x11, 0,
		0xff, jpegHuffmanTables, 0, 40, 0)
	dc, ac := [16]byte{1}, [16]byte{1, 1, 1}
	frame = append(frame, dc[:]...)
	frame = append(frame, 0, 0x10)
	frame = append(frame, ac[:]...)
	frame = append(frame, 0x01, 0x00, 0x40)

	// Restart after each group of four zero DC differences, then turn
	// restarts off. Each AC block is 01 10, a positive value followed by EOB.
	frame = append(frame, 0xff, jpegRestartInterval, 0, 4, 0, 4,
		0xff, jpegStartOfScan, 0, 8, 1, 1, 0, 0, 0, 0,
		0x0f, 0xff, 0xd0, 0x0f, 0xff, 0xd1, 0x0f, 0xff, 0xd2, 0x0f,
		0xff, jpegRestartInterval, 0, 4, 0, 0,
		0xff, jpegStartOfScan, 0, 8, 1, 1, 0, 1, 63, 1)
	frame = append(frame, bytes.Repeat([]byte{0x66}, 8)...)
	refinement := len(frame)
	// EOB run 16 (110 0000) still needs a refinement bit for each
	// nonzero coefficient. Sixteen ones plus padding require two stuffed FFs.
	frame = append(frame, 0xff, jpegStartOfScan, 0, 8, 1, 1, 0, 1, 63, 0x10,
		0xc1, 0xff, 0, 0xff, 0, 0xff, jpegEndOfImage)

	wrongRestart := bytes.Clone(frame)
	wrongRestart[bytes.Index(frame, []byte{0xff, 0xd1})+1] = 0xd2
	shortAC := append(bytes.Clone(frame[:refinement-1]), frame[refinement:]...)
	shortRefinement := append(bytes.Clone(frame[:len(frame)-4]), 0xff, jpegEndOfImage)
	for _, tc := range []struct {
		name  string
		frame []byte
		want  bool
	}{
		{"complete", frame, true},
		{"wrong restart", wrongRestart, false},
		{"short AC with intact refinement", shortAC, false},
		{"short refinement with intact EOI", shortRefinement, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := jpeg.Decode(bytes.NewReader(tc.frame)); (err == nil) != tc.want {
				t.Fatalf("unexpected fixture decode result: %v", err)
			}
			if got := JPEGScansComplete(t.Context(), tc.frame, nil); got != tc.want {
				t.Fatalf("JPEGScansComplete = %t, want %t", got, tc.want)
			}
		})
	}
}
