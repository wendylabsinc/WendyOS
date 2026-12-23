package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestMissingBeamsLeaveUnknownSpace(t *testing.T) {
	s := sweep{TimeNS: 200000000, Odom: []float64{0, 0, 0}, Ranges: make([]float64, 360)}
	var in, out bytes.Buffer
	write := func() {
		t.Helper()
		if err := json.NewEncoder(&in).Encode(s); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if err := reconstruct(&in, &out); err == nil || !strings.Contains(err.Error(), "no usable scans") || out.Len() != 0 {
		t.Fatalf("all-dropout survey: %v, %s", err, out.Bytes())
	}
	// Look straight left (+Y) at a wall, leaving the entire right half unseen.
	for i := 255; i <= 285; i++ {
		s.Ranges[i] = 2
	}
	write()
	if err := reconstruct(&in, &out); err != nil {
		t.Fatal(err)
	}
	var got surveyMap
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Free) == 0 || len(got.Occupied) == 0 {
		t.Fatal("missing free or occupied cells")
	}
	for _, cell := range append(got.Free, got.Occupied...) {
		if cell[1] < -1 {
			t.Fatalf("missing beam mapped the right side: %v", cell)
		}
	}
}
