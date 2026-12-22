package camera

import (
	"bytes"
	"testing"
)

func TestHasJPEGScanData(t *testing.T) {
	// Header dimensions are checked by the caller. Focus on the scan
	// boundaries, including markers that can appear inside a scan.
	const (
		start = "\xff\xd8"
		scan  = "\xff\xda\x00\x08\x01\x01\x00\x00\x3f\x00"
		end   = "\xff\xd9"
	)
	for _, tt := range []struct {
		name string
		data string
		want bool
	}{
		{"missing start", scan + "data" + end, false},
		{"thumbnail only", start + "\xff\xe1\x00\x06" + start + end + scan + "data", false},
		{"bad segment length", start + "\xff\xe0\x00\x01" + scan + "data" + end, false},
		{"short scan header", start + "\xff\xda\x00\x02" + "data" + end, false},
		{"wrong component count", start + "\xff\xda\x00\x08\x03\x01\x00\x00\x3f\x00" + "data" + end, false},
		{"no scan", start + end, false},
		{"empty scan", start + scan + end, false},
		{"fill and restart only", start + scan + "\xff\xff\xd0\xff" + end, false},
		{"short second scan", start + scan + "data" + scan + end, false},
		{"truncated", start + scan + "data\xff", false},
		{"stuffed byte", start + scan + "\xff\x00" + end, true},
		{"restart and padding", start + scan + "a\xff\xd7b" + end + "\x00\xff", true},
		{"multiple scans", start + scan + "a" + scan + "b" + end, true},
	} {
		if got := HasJPEGScanData([]byte(tt.data)); got != tt.want {
			t.Errorf("%s: HasJPEGScanData = %t, want %t", tt.name, got, tt.want)
		}
	}

	truncated := append([]byte(start+scan), bytes.Repeat([]byte{0x42}, 4<<20)...)
	if allocs := testing.AllocsPerRun(10, func() {
		if HasJPEGScanData(truncated) {
			t.Fatal("accepted a scan without an end marker")
		}
	}); allocs != 0 {
		t.Fatalf("scan check allocated %g objects per frame", allocs)
	}
}
