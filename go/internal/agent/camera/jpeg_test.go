package camera

import (
	"bytes"
	"image"
	"image/color"
	"testing"
)

// Only the framing and the storage estimate are under test here. The
// embedded thumbnail must not set the coding mode of the outer picture.
func TestJPEGFrameForDecode(t *testing.T) {
	for _, tc := range []struct {
		name          string
		model         color.Model
		marker        byte
		extra         []byte
		bytesPerPixel int64
	}{
		{"gray", color.GrayModel, jpegBaseline, nil, 1},
		{"color", color.YCbCrModel, jpegBaseline, nil, 3},
		{"progressive", color.YCbCrModel, jpegProgressive, nil, 15},
		{"color conversion", color.RGBAModel, jpegExtended, nil, 7},
		{"late color information", color.YCbCrModel, jpegBaseline, []byte{0xff, 0xee, 0, 2}, 7},
		{"four components", color.CMYKModel, jpegProgressive, nil, 24},
		{"multiple frame headers", color.YCbCrModel, jpegProgressive, []byte{0xff, jpegBaseline, 0, 2}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := []byte{0xff, 0xd8, 0xff, 0xe1, 0, 4, 0xff, jpegProgressive, 0xff, tc.marker, 0, 2}
			buf = append(buf, tc.extra...)
			buf = append(buf, 0xff, 0xda, 0, 2, 1, 2, 3, 0xff, 0xd9)
			cfg := image.Config{ColorModel: tc.model, Width: 33, Height: 9}
			frame, size := JPEGFrameForDecode(append(bytes.Clone(buf), 0, 0), cfg)
			want := 64 * 32 * tc.bytesPerPixel
			if size != want || (want == 0 && frame != nil) || (want > 0 && !bytes.Equal(frame, buf)) {
				t.Fatalf("got %d frame bytes, %d buffer bytes, want buffer estimate %d", len(frame), size, want)
			}
		})
	}
}
