package usbthermal

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

// A USB short transfer may succeed at the transport layer. Its missing bytes
// must not be interpreted as a ready status or a complete command response.
type shortControlDevice struct {
	*fakeDevice
	call, faultAt, transferred int
}

func (d *shortControlDevice) Control(rt, request uint8, value, index uint16, data []byte, timeout time.Duration) (int, error) {
	d.call++
	n, err := d.fakeDevice.Control(rt, request, value, index, data, timeout)
	if d.call == d.faultAt && err == nil {
		return d.transferred, nil
	}
	return n, err
}

func TestStartRejectsIncompleteControlTransfers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		at, n int
	}{
		{"command", 1, 17},
		{"initial status", 2, 0},
		{"empty model response", 3, 0},
		{"truncated model response", 3, 4},
		{"oversize model response", 3, modelResponseBytes + 1},
		{"negative model response", 3, -1},
		{"final status", 4, 0},
		{"stream response", 7, 0},
		{"second stream response", 12, 0},
		{"second final status", 13, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dev := &shortControlDevice{fakeDevice: newFakeDevice(), faultAt: tc.at, transferred: tc.n}
			sleep, _ := recordSleeps()
			s := &session{dev: dev, sleep: sleep}
			_, err := s.start(context.Background(), tc001MaxName)
			if err == nil {
				t.Fatal("incomplete control transfer was accepted")
			}
			t.Log(err)
			if err := s.stop(); err != nil {
				t.Fatal(err)
			}
			calls := dev.callLog()
			if tc.at >= 9 && calls[len(calls)-3] != "setintf 1 0" {
				t.Fatalf("stream not idled: %q", calls)
			}
			if !slices.Equal(calls[len(calls)-2:], []string{"release 1", "release 0"}) {
				t.Fatalf("interfaces not released: %q", calls)
			}
		})
	}
}

func TestStartValidatesModelBeforeStreaming(t *testing.T) {
	for _, tc := range []struct {
		model string
		valid bool
	}{
		{tc001MaxName, true},
		{tc001MaxName + strings.Repeat("\x00", modelResponseBytes-len(tc001MaxName)), true},
		{"", false},
		{"TC001", false},
		{"P3", false},
		{tc001MaxName + "X", false},
		{tc001MaxName + "\x00P3", false},
	} {
		t.Run(tc.model, func(t *testing.T) {
			dev := newFakeDevice()
			dev.model = tc.model
			sleep, _ := recordSleeps()
			s := &session{dev: dev, sleep: sleep}
			model, err := s.start(context.Background(), tc001MaxName)
			if tc.valid {
				if err != nil || model != tc001MaxName {
					t.Fatalf("model=%q err=%v", model, err)
				}
			} else {
				if err == nil {
					t.Fatal("unverified model was allowed to stream")
				}
				for _, call := range dev.callLog() {
					if strings.HasPrefix(call, "cmd 012f") {
						t.Fatalf("started unsupported model: %q", dev.callLog())
					}
				}
			}
			if err := s.stop(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
