//go:build linux

package nanprovider

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
)

func TestNANDataScheduleAppliesEnabledBands(t *testing.T) {
	var defaults *localmesh.NANSchedule
	const both = "schedule map_id=1 2437:0e000000 5220:f0ffff00"
	for _, tt := range []struct {
		name       string
		disableLow bool
		reject     []string
		want       []string
		detail     string
	}{
		{"default", false, nil, []string{both}, "channel 6 (3 slots), channel 44 (20 slots)"},
		{"low fallback", false, []string{both}, []string{both, "schedule-default"}, "channel 6 (3 slots)"},
		{"high fallback", false, []string{both, "schedule-default"}, []string{both, "schedule-default", "schedule map_id=1 5220:f0ffff00"}, "channel 44 (20 slots)"},
		{"high only", true, nil, []string{"schedule map_id=1 5220:feff1f00"}, "channel 44 (20 slots)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			run := func(_ context.Context, args ...string) error {
				command := strings.Join(args, " ")
				calls = append(calls, command)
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
				t.Fatalf("calls %v, status %q, wanted %v and %q", calls, schedule.detail, tt.want, tt.detail)
			}
		})
	}
}
