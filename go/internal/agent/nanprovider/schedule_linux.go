//go:build linux

package nanprovider

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
)

type nanSchedule struct {
	settings     localmesh.NANSchedule
	uniformSlots bool
	detail       string
}

func (s *nanSchedule) apply(ctx context.Context, owned bool, run func(context.Context, ...string) error) error {
	// A session owned by another application keeps the existing startup
	// behavior. The configurable schedule applies to an agent-owned session.
	if !owned {
		s.detail = "shared radio schedule"
		return run(ctx, "schedule-default")
	}
	low, high := s.settings.LowBand, s.settings.HighBand
	if s.uniformSlots && low.Enabled && low.Channel == 6 && low.Slots == 3 &&
		high.Enabled && high.Channel == 44 && high.Slots == 20 {
		// Keep both stock channels and their slot counts. Spread the high
		// slots so any two consecutive slots include a high-band opportunity.
		if err := applyPreferredSchedule(ctx, run, "schedule", "map_id=1", "2437:04040400", "5220:5adbdab6"); err == nil {
			s.detail = "channel 6 (3 slots), channel 44 (20 slots), evenly spaced trial"
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	lowFrequency := 2407 + 5*low.Channel
	if low.Channel == 14 {
		lowFrequency = 2484
	}
	lowSlots := uint32(0)
	if low.Enabled {
		lowSlots = low.Slots
	}
	lowMap := nanScheduleMap(lowFrequency, 1, low.Slots)
	highMap := nanScheduleMap(5000+5*high.Channel, 1+lowSlots, high.Slots)
	var preferredErr, lowErr error
	if high.Enabled {
		args := []string{"schedule", "map_id=1"}
		if low.Enabled {
			args = append(args, lowMap)
		}
		preferredErr = applyPreferredSchedule(ctx, run, append(args, highMap)...)
		if preferredErr == nil {
			s.detail = fmt.Sprintf("channel %d (%d slots)", high.Channel, high.Slots)
			if low.Enabled {
				s.detail = fmt.Sprintf("channel %d (%d slots), %s", low.Channel, low.Slots, s.detail)
			}
			return nil
		}
		if !low.Enabled {
			return preferredErr
		}
	}
	if low.Enabled && ctx.Err() == nil {
		if low.Channel == 6 && low.Slots == 3 {
			lowErr = run(ctx, "schedule-default")
		} else {
			lowErr = run(ctx, "schedule", "map_id=1", lowMap)
		}
		if lowErr == nil {
			s.detail = fmt.Sprintf("channel %d (%d slots)", low.Channel, low.Slots)
			return nil
		}
	}
	if high.Enabled && ctx.Err() == nil {
		if err := run(ctx, "schedule", "map_id=1", highMap); err != nil {
			return errors.Join(preferredErr, lowErr, err)
		}
		s.detail = fmt.Sprintf("channel %d (%d slots)", high.Channel, high.Slots)
		return nil
	}
	return errors.Join(preferredErr, lowErr, ctx.Err())
}

func applyPreferredSchedule(ctx context.Context, run func(context.Context, ...string) error, args ...string) error {
	firstErr := run(ctx, args...)
	if firstErr == nil {
		return nil
	}
	// A self-managed radio can learn its regulatory domain just after NAN
	// starts. Retry the preferred schedule once before publishing discovery
	// or settling on the portable fallback.
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return errors.Join(firstErr, ctx.Err())
	case <-timer.C:
		return run(ctx, args...)
	}
}

func nanScheduleMap(frequency, start, slots uint32) string {
	var bitmap [4]byte
	binary.LittleEndian.PutUint32(bitmap[:], ((1<<slots)-1)<<start)
	return fmt.Sprintf("%d:%x", frequency, bitmap)
}
