//go:build linux

package bluetooth

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestRegistrationMonitorRequiresSustainedSilence(t *testing.T) {
	for _, mode := range []string{"stalled", "replies", "new event", "no commands", "counter reset", "adapter changed", "gap", "other failure", "busy", "late reply", "late link", "cancelled", "too fast", "unreadable", "index changed"} {
		t.Run(mode, func(t *testing.T) {
			var r RegistrationMonitor
			var calls int
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			now := time.Unix(100, 0)
			s := hciSample{address: "01:02:03:04:05:06", commands: 495821, events: 1311344, received: 92190693}
			for i := range 10 {
				s.commands++
				now = now.Add(7 * time.Second)
				if mode == "too fast" {
					now = now.Add(-2 * time.Second)
				}
				if i == 5 {
					switch mode {
					case "replies":
						s.received++
					case "new event":
						s.events++
					case "no commands":
						s.commands--
					case "counter reset":
						s.commands = 1
					case "adapter changed":
						s.address = "11:22:33:44:55:66"
					case "gap":
						now = now.Add(time.Minute)
					case "other failure":
						r.Observe(ctx, -1, errors.New("other"), zap.NewNop())
					case "index changed":
						s.index++
					}
				}
				reads := 0
				r.observe(ctx, now, s.index, errors.New("registration"), zap.NewNop(), func(int) (hciSample, error) {
					reads++
					if mode == "busy" && i == 5 || mode == "late link" && reads == 2 {
						busy := s
						busy.busy = true
						return busy, nil
					}
					if mode == "unreadable" && i == 5 {
						return hciSample{}, errors.New("no access")
					}
					if mode == "late reply" && reads == 2 {
						s.received++
					}
					if mode == "cancelled" && i == 9 {
						cancel()
					}
					return s, nil
				}, func(int) func(hciSample) error {
					return func(got hciSample) error {
						if i != 9 || got != s {
							t.Fatalf("unexpected recovery at %d: %v", i, got)
						}
						calls++
						return nil
					}
				})
			}
			want := 0
			if mode == "stalled" {
				want = 1
			}
			if calls != want {
				t.Fatalf("got %d recovery calls, want %d", calls, want)
			}
		})
	}
}

func TestRegistrationMonitorCountsPendingLinks(t *testing.T) {
	info := make([]byte, hciDevInfoSize)
	copy(info[10:16], []byte{6, 5, 4, 3, 2, 1})
	binary.NativeEndian.PutUint32(info[60:], 495821)
	binary.NativeEndian.PutUint32(info[64:], 1311344)
	binary.NativeEndian.PutUint32(info[84:], 92190693)
	list := make([]byte, hciConnListHdrSize+hciConnInfoSize)
	got := controllerSample(info, list)
	want := hciSample{address: "01:02:03:04:05:06", commands: 495821, events: 1311344, received: 92190693}
	if got != want {
		t.Fatalf("sample %+v", got)
	}
	binary.NativeEndian.PutUint16(list[2:], 1)
	if !controllerSample(info, list).busy {
		t.Fatal("ignored pending connection")
	}
}

func TestNonPiStallBackoffAndProgress(t *testing.T) {
	var r RegistrationMonitor
	s := hciSample{index: 12, address: "01:02:03:04:05:06"}
	cause := errors.New("registration failed")
	now := time.Unix(100, 0)
	for i := range 13 {
		s.commands++
		if i == 12 {
			s.events++
		}
		got := r.observe(t.Context(), now, s.index, cause, zap.NewNop(), func(index int) (hciSample, error) {
			if index != s.index {
				t.Fatal("wrong controller")
			}
			return s, nil
		}, func(int) func(hciSample) error { return nil })
		if i < 9 || i == 12 {
			if got != cause {
				t.Fatalf("unexpected diagnosis at %d: %v", i, got)
			}
			now = now.Add(7 * time.Second)
			continue
		}
		var hint interface{ CarrierRetryDelay() time.Duration }
		if !errors.Is(got, cause) || !errors.As(got, &hint) || hint.CarrierRetryDelay() != time.Minute || !strings.Contains(got.Error(), "hci12 unresponsive") {
			t.Fatalf("missing diagnosis or backoff: %v", got)
		}
		now = now.Add(time.Minute + 2*time.Second)
	}
}

func TestRunningControllerHealth(t *testing.T) {
	var h ControllerHealth
	s := hciSample{index: 2, busy: true}
	now := time.Unix(100, 0)
	for i := range 11 {
		s.commands++
		if i == 10 {
			s.received++
		}
		if h.update(now, s) != (i == 9) {
			t.Fatalf("unexpected health at %d", i)
		}
		now = now.Add(7 * time.Second)
	}
}

func TestQuietControllerProbe(t *testing.T) {
	for _, mode := range []string{"stalled", "busy stalled", "reply", "late reply", "event", "queued", "denied", "cancelled", "active", "adapter changed", "reset"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var h ControllerHealth
			s := hciSample{index: 2, commands: 40, busy: mode == "busy stalled"}
			now := time.Unix(100, 0)
			var calls int
			for i := 0; i <= 13; i++ {
				if mode == "active" {
					s.received++
				}
				if mode == "cancelled" && i == 9 {
					cancel()
				}
				if i == 10 {
					switch mode {
					case "reply":
						s.received++
					case "adapter changed":
						s.address = "new"
					case "reset":
						s.commands = 1
					}
				}
				if i == 12 {
					switch mode {
					case "late reply":
						s.received++
					case "event":
						s.events++
					}
				}
				if i == 13 {
					s.events++
				}
				stalled := h.check(ctx, now, s, func(index int) error {
					if index != 2 || i < 9 {
						t.Fatalf("probe hci%d at sample %d", index, i)
					}
					calls++
					if mode == "denied" {
						return errors.New("no access")
					}
					if mode != "queued" {
						s.commands++
					}
					return nil
				})
				want := (mode == "stalled" || mode == "busy stalled") && i == 12
				if stalled != want {
					t.Fatalf("stalled=%t at sample %d", stalled, i)
				}
				now = now.Add(ControllerCheckInterval)
			}
			want := 3
			switch mode {
			case "active", "cancelled":
				want = 0
			case "reply", "queued", "denied", "adapter changed", "reset":
				want = 1
			}
			if calls != want {
				t.Fatalf("%d queries, want %d", calls, want)
			}
		})
	}
}

func TestProbeBackoffAndRecovery(t *testing.T) {
	var h ControllerHealth
	var sent []int
	s := hciSample{}
	for i := range 24 {
		if i == 22 {
			s.received++
		}
		stalled := h.check(t.Context(), time.Unix(int64(i*7), 0), s, func(int) error {
			s.commands++
			sent = append(sent, i)
			return nil
		})
		if stalled != (i >= 12 && i < 22) {
			t.Fatalf("stalled=%t at sample %d", stalled, i)
		}
	}
	if !slices.Equal(sent, []int{9, 10, 11, 20}) {
		t.Fatalf("unexpected probe schedule %v", sent)
	}
}
