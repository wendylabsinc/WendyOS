//go:build linux

package nanprovider

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
)

func TestNANDataScheduleAppliesEnabledBands(t *testing.T) {
	var defaults *localmesh.NANSchedule
	const both = "schedule map_id=1 2437:0e000000 5220:f0ffff00"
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
		{"low fallback", false, false, []string{both}, []string{both, both, "schedule-default"}, "channel 6 (3 slots)"},
		{"high fallback", false, false, []string{both, "schedule-default"}, []string{both, both, "schedule-default", "schedule map_id=1 5220:f0ffff00"}, "channel 44 (20 slots)"},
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

func TestNANUniformSlotTrialPreservesConfiguredBands(t *testing.T) {
	const trial = "schedule map_id=1 2437:04040400 5220:5adbdab6"
	const stock = "schedule map_id=1 2437:0e000000 5220:f0ffff00"
	const custom = "schedule map_id=1 2437:0e000000 5765:f0ffff00"
	for _, tt := range []struct {
		name        string
		highChannel uint32
		rejectTrial bool
		want        []string
	}{
		{"accepted", 44, false, []string{trial}},
		{"unsupported", 44, true, []string{trial, trial, stock}},
		{"custom channel", 153, false, []string{custom}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var defaults *localmesh.NANSchedule
				schedule := nanSchedule{settings: defaults.Effective(), uniformSlots: true}
				schedule.settings.HighBand.Channel = tt.highChannel
				var calls []string
				run := func(_ context.Context, args ...string) error {
					command := strings.Join(args, " ")
					calls = append(calls, command)
					if tt.rejectTrial && command == trial {
						return errors.New("radio does not support the trial schedule")
					}
					return nil
				}
				if err := schedule.apply(context.Background(), true, run); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(calls, tt.want) {
					t.Fatalf("calls %v, want %v", calls, tt.want)
				}
			})
		})
	}
}
