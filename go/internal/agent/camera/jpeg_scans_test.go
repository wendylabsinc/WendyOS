package camera

import (
	"bytes"
	"image"
	"image/jpeg"
	"slices"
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

func TestJPEGScanQuantizers(t *testing.T) {
	// Use a color frame with two quantizers. Abbreviated MJPEG may omit
	// its standard Huffman tables, but still needs both quantizers.
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 16, 16)), nil); err != nil {
		t.Fatal(err)
	}
	data := encoded.Bytes()
	dht := bytes.Index(data, []byte{0xff, jpegHuffmanTables})
	sos := bytes.Index(data, []byte{0xff, jpegStartOfScan})
	sof := bytes.Index(data, []byte{0xff, jpegBaseline})
	if sof < 2 || dht <= sof || sos <= dht {
		t.Fatal("missing JPEG headers")
	}
	// Put the tables after the frame header and before the first scan.
	// Use extended sequential coding so a 16-bit table is permitted.
	prefix := slices.Concat(data[:2], data[sof:dht])
	prefix[3] = jpegExtended
	y := append([]byte{0}, bytes.Repeat([]byte{1}, 64)...)
	c := append([]byte{1}, bytes.Repeat([]byte{2}, 64)...)
	wide := append([]byte{0x10}, bytes.Repeat([]byte{0, 1}, 64)...)
	tables := slices.Concat(y, c)
	change := func(i int, value byte) []byte {
		data := bytes.Clone(tables)
		data[i] = value
		return data
	}
	for _, tc := range []struct {
		name   string
		lumaID byte
		tables []byte
		want   bool
	}{
		{"both tables", 0, tables, true},
		{"mixed precision", 0, slices.Concat(wide, c), true},
		{"alternate luma ID", 2, change(0, 2), true},
		{"invalid frame selector", 4, tables, false},
		{"absent", 0, nil, false},
		{"empty segment", 0, []byte{}, false},
		{"missing chroma", 0, y, false},
		{"missing luma", 0, change(0, 2), false},
		{"invalid ID", 0, change(0, 4), false},
		{"short 16-bit table", 0, change(0, 0x10), false},
		{"invalid precision", 0, change(0, 0x20), false},
		{"short second table", 0, tables[:len(tables)-1], false},
		{"zero quantizer", 0, change(1, 0), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := bytes.Clone(prefix)
			frame[2+4+8] = tc.lumaID // SOI, SOF marker and length, then the first component's Tq
			if tc.tables != nil {
				frame = append(frame, 0xff, jpegQuantizationTables, 0, byte(2+len(tc.tables)))
				frame = append(frame, tc.tables...)
			}
			frame = append(frame, data[sos:]...)
			if tc.want {
				full := slices.Concat(frame[:2], data[dht:sos], frame[2:])
				if _, err := jpeg.Decode(bytes.NewReader(full)); err != nil {
					t.Fatal(err)
				}
			}
			if got := JPEGScansComplete(t.Context(), frame, data[dht:sos]); got != tc.want {
				t.Fatalf("JPEGScansComplete = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestJPEGQuantizersPerScan(t *testing.T) {
	sof := []byte{8, 0, 8, 0, 8, 3, 1, 0x11, 0, 2, 0x11, 1, 3, 0x11, 1}
	sos := []byte{1, 1, 0, 0, 0, 0}
	q := jpegQuantizers{true}
	if q.components(sof, sos) != 1 {
		t.Fatal("luma scan required a chroma table")
	}
	for i := range len(sof) {
		if q.components(sof[:i], sos) != 0 {
			t.Fatalf("accepted %d-byte frame header", i)
		}
	}
	for i := range len(sos) {
		if q.components(sof, sos[:i]) != 0 {
			t.Fatalf("accepted %d-byte scan header", i)
		}
	}
	sos[1] = 2
	if q.components(sof, sos) != 0 {
		t.Fatal("accepted chroma without its table")
	}
	if !q.parse(bytes.Repeat([]byte{1}, 65)) || q.components(sof, sos) != 2 {
		t.Fatal("rejected chroma after its table arrived")
	}
}

func TestJPEGScanMarkers(t *testing.T) {
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, image.NewGray(image.Rect(0, 0, 16, 16)), nil); err != nil {
		t.Fatal(err)
	}
	data := encoded.Bytes()
	sos := bytes.Index(data, []byte{0xff, jpegStartOfScan})
	if sos < 2 {
		t.Fatal("missing scan")
	}
	for _, at := range []int{2, sos} {
		// Metadata may precede or follow the frame header. Decoders can
		// return dimensions before noticing an unreadable later segment.
		for _, marker := range []byte{jpegFirstApplication, jpegFirstApplication + 1, jpegApplication14, jpegLastApplication, jpegComment, 0xc3, 0xf0, jpegStartOfImage, jpegEndOfImage, jpegTemporary} {
			frame := slices.Concat(data[:at], []byte{0xff, marker, 0, 4, 1, 2}, data[at:])
			want := marker == jpegComment || (marker >= jpegFirstApplication && marker <= jpegLastApplication)
			if got := JPEGScansComplete(t.Context(), frame, nil); got != want {
				t.Errorf("marker %#x at %d: complete = %t, want %t", marker, at, got, want)
			}
			if _, ok := JPEGFrameInBuffer(frame); !ok {
				t.Errorf("capture gate rejected a complete buffer with marker %#x at %d", marker, at)
			}
		}
	}
}
