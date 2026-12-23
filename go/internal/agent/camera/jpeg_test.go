package camera

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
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

func TestJPEGProgressiveChromaBuffers(t *testing.T) {
	for _, tc := range []struct {
		name          string
		width, height int
		y, cb, cr     byte
		samples       int64
	}{
		{"4608x3456 4:2:0", 4608, 3456, 0x22, 0x11, 0x11, 4608*3456 + 2*2304*1728},
		{"5120x2880 4:2:0", 5120, 2880, 0x22, 0x11, 0x11, 5120*2880 + 2*2560*1440},
		{"padded 4:2:2", 33, 9, 0x21, 0x11, 0x11, 48*16 + 2*24*16},
		{"scaled 4:2:2", 33, 9, 0x41, 0x21, 0x21, 64*16 + 2*32*16},
		{"4:4:4", 33, 9, 0x11, 0x11, 0x11, 3 * 40 * 16},
		{"4:4:0", 33, 9, 0x12, 0x11, 0x11, 40*16 + 2*40*8},
		{"4:1:1", 33, 9, 0x41, 0x11, 0x11, 64*16 + 2*16*16},
		{"4:1:0", 33, 9, 0x42, 0x11, 0x11, 64*16 + 2*16*8},
		{"unequal chroma", 64, 32, 0x22, 0x11, 0x21, 3 * 64 * 32},
		{"luma subsampled", 64, 32, 0x11, 0x21, 0x21, 3 * 64 * 32},
		{"nonstandard vertical ratio", 64, 32, 0x14, 0x11, 0x11, 3 * 64 * 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A real frame header is sufficient to estimate storage before decoding.
			data := []byte{0xff, jpegStartOfImage, 0xff, jpegProgressive, 0, 17, 8,
				byte(tc.height >> 8), byte(tc.height), byte(tc.width >> 8), byte(tc.width),
				3, 1, tc.y, 0, 2, tc.cb, 1, 3, tc.cr, 1,
				0xff, jpegStartOfScan, 0, 2}
			blocks := ((tc.width + 7) / 8) * ((tc.height + 7) / 8)
			data = append(data, make([]byte, (blocks+7)/8)...)
			data = append(data, 0xff, jpegEndOfImage)
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if _, got := JPEGFrameForDecode(data, cfg); got != tc.samples*5 {
				t.Fatalf("got %d buffer bytes, want %d", got, tc.samples*5)
			}
		})
	}
}
