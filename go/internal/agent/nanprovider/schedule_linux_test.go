//go:build linux

package nanprovider

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/bits"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
)

func TestNANDataScheduleAppliesEnabledBands(t *testing.T) {
	var defaults *localmesh.NANSchedule
	const both = "schedule map_id=1 2437:04040400 5220:5adbdab6"
	const contiguous = "schedule map_id=1 2437:0e000000 5220:f0ffff00"
	for _, tt := range []struct {
		name       string
		disableLow bool
		rejectOnce bool
		reject     []string
		want       []string
		detail     string
	}{
		{"default", false, false, nil, []string{both}, "channel 6 (3 slots), channel 44 (20 slots)"},
		{"regulatory startup", false, true, nil, []string{both, both}, "channel 6 (3 slots), channel 44 (20 slots)"},
		{"contiguous fallback", false, false, []string{both}, []string{both, both, contiguous}, "channel 6 (3 slots), channel 44 (20 slots)"},
		{"low fallback", false, false, []string{both, contiguous}, []string{both, both, contiguous, "schedule-default"}, "channel 6 (3 slots)"},
		{"high fallback", false, false, []string{both, contiguous, "schedule-default"}, []string{both, both, contiguous, "schedule-default", "schedule map_id=1 5220:f0ffff00"}, "channel 44 (20 slots)"},
		{"high only", true, false, nil, []string{"schedule map_id=1 5220:feff1f00"}, "channel 44 (20 slots)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var calls []string
				run := func(_ context.Context, args ...string) error {
					command := strings.Join(args, " ")
					calls = append(calls, command)
					if tt.rejectOnce && time.Since(start) < 3*time.Second {
						return errors.New("radio is still initializing its regulatory domain")
					}
					for _, reject := range tt.reject {
						if command == reject {
							return errors.New("radio does not support this schedule")
						}
					}
					return nil
				}
				schedule := nanSchedule{settings: defaults.Effective()}
				schedule.settings.LowBand.Enabled = !tt.disableLow
				if err := schedule.apply(context.Background(), true, run); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(calls, tt.want) || schedule.detail != tt.detail {
					t.Fatalf("calls %v, status %q", calls, schedule.detail)
				}
			})
		})
	}
}

func TestNANDataScheduleStartupCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		var defaults *localmesh.NANSchedule
		schedule := nanSchedule{settings: defaults.Effective()}
		calls := 0
		run := func(context.Context, ...string) error {
			calls++
			return errors.New("radio not ready")
		}
		if err := schedule.apply(ctx, true, run); !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
			t.Fatalf("schedule error %v after %d calls", err, calls)
		}
	})
}

func TestNANDistributedScheduleUsesConfiguredHighBand(t *testing.T) {
	for _, tc := range []struct {
		slots   uint32
		command string
	}{
		{20, "schedule map_id=1 2437:04040400 5765:5adbdab6"},
		{24, "schedule map_id=1 2437:04040400 5765:dadbdbdf"},
		{12, "schedule map_id=1 2437:04040400 5765:5252522a"},
	} {
		var defaults *localmesh.NANSchedule
		schedule := nanSchedule{settings: defaults.Effective()}
		schedule.settings.HighBand.Channel = 153
		schedule.settings.HighBand.Slots = tc.slots
		var calls []string
		err := schedule.apply(t.Context(), true, func(_ context.Context, args ...string) error {
			calls = append(calls, strings.Join(args, " "))
			return nil
		})
		if err != nil || !reflect.DeepEqual(calls, []string{tc.command}) {
			t.Fatalf("%d slots: %v, %v", tc.slots, calls, err)
		}
	}
}

func TestNANHighBandSizesKeepLowBandSlots(t *testing.T) {
	const low = uint32(1<<2 | 1<<10 | 1<<18)
	for slots := uint32(1); slots <= 28; slots++ {
		got := spreadHighBitmap(slots)
		raw, err := hex.DecodeString(got)
		if err != nil || len(raw) != 4 {
			t.Fatalf("%d slots: bitmap %q", slots, got)
		}
		mask := binary.LittleEndian.Uint32(raw)
		if bits.OnesCount32(mask) != int(slots) || mask&low != 0 || mask&1 != 0 {
			t.Fatalf("%d slots: %032b overlaps the low band or discovery slot, or has the wrong size", slots, mask)
		}
	}
	if got := spreadHighBitmap(28); got != "fafbfbff" {
		t.Fatalf("28 slots = %s, want every free slot", got)
	}
	if spreadHighBitmap(0) != "" || spreadHighBitmap(29) != "" {
		t.Fatal("out-of-range sizes must fall back to the contiguous map")
	}
}

func TestNANTwentyEightSlotsKeepTheDistributedLowBand(t *testing.T) {
	var calls []string
	run := func(_ context.Context, args ...string) error {
		calls = append(calls, strings.Join(args, " "))
		return nil
	}
	var defaults *localmesh.NANSchedule
	schedule := nanSchedule{settings: defaults.Effective()}
	schedule.settings.HighBand.Slots = 28
	if err := schedule.apply(context.Background(), true, run); err != nil {
		t.Fatal(err)
	}
	if want := []string{"schedule map_id=1 2437:04040400 5220:fafbfbff"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls %v, want %v", calls, want)
	}
}

func TestSharedNANScheduleNeverReplacesActiveMap(t *testing.T) {
	var defaults *localmesh.NANSchedule
	s := nanSchedule{settings: defaults.Effective()}
	s.settings.HighBand.Slots = 12
	rejected := errors.New("shared schedule unavailable")
	var calls []string
	err := s.apply(t.Context(), false, func(_ context.Context, args ...string) error {
		calls = append(calls, strings.Join(args, " "))
		return rejected
	})
	if !errors.Is(err, rejected) || !reflect.DeepEqual(calls, []string{"schedule-default"}) {
		t.Fatalf("shared schedule calls %v, err %v", calls, err)
	}
}
