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
	settings        localmesh.NANSchedule
	detail          string
	recoverHighBand func(context.Context, uint32)
}

func (s *nanSchedule) apply(ctx context.Context, owned bool, run func(context.Context, ...string) error) error {
	// A session owned by another application keeps the existing startup
	// behavior. The configurable schedule applies to an agent-owned session.
	if !owned {
		s.detail = "shared radio schedule"
		return run(ctx, "schedule-default")
	}
	low, high := s.settings.LowBand, s.settings.HighBand
	lowFrequency := 2407 + 5*low.Channel
	if low.Channel == 14 {
		lowFrequency = 2484
	}
	lowSlots := uint32(0)
	if low.Enabled {
		lowSlots = low.Slots
	}
	lowMap := nanScheduleMap(lowFrequency, 1, low.Slots)
	highFrequency := 5000 + 5*high.Channel
	highMap := nanScheduleMap(highFrequency, 1+lowSlots, high.Slots)
	var preferredErr, lowErr error
	if high.Enabled {
		args := []string{"schedule", "map_id=1"}
		if low.Enabled {
			args = append(args, lowMap)
		}
		args = append(args, highMap)
		// Slot 0 remains available for discovery. Distributing the remaining
		// opportunities keeps bulk and return traffic from waiting through a
		// long contiguous gap on the high band.
		var highBitmap string
		if low.Enabled && low.Channel == 6 && low.Slots == 3 {
			switch high.Slots {
			case 20:
				highBitmap = "5adbdab6"
			case 24:
				highBitmap = "dadbdbdf"
			default:
				highBitmap = spreadHighBitmap(high.Slots)
			}
		}
		if highBitmap == "" {
			preferredErr = s.applyPreferredSchedule(ctx, highFrequency, run, args...)
		} else {
			preferredErr = s.applyPreferredSchedule(ctx, highFrequency, run, "schedule", "map_id=1",
				"2437:04040400", fmt.Sprintf("%d:%s", highFrequency, highBitmap))
			if preferredErr != nil && ctx.Err() == nil {
				// Radios that reject a distributed map can still use both bands.
				preferredErr = run(ctx, args...)
			}
		}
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

func (s *nanSchedule) applyPreferredSchedule(ctx context.Context, frequency uint32, run func(context.Context, ...string) error, args ...string) error {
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
		if s.recoverHighBand != nil {
			s.recoverHighBand(ctx, frequency)
		}
		if err := ctx.Err(); err != nil {
			return errors.Join(firstErr, err)
		}
		return run(ctx, args...)
	}
}

func nanScheduleMap(frequency, start, slots uint32) string {
	var bitmap [4]byte
	binary.LittleEndian.PutUint32(bitmap[:], ((1<<slots)-1)<<start)
	return fmt.Sprintf("%d:%x", frequency, bitmap)
}

// The distributed low-band map uses slots 2, 10 and 18; slot 0 stays free
// for discovery.
const distributedLowSlots = 1<<0 | 1<<2 | 1<<10 | 1<<18

// spreadHighBitmap spreads slots evenly over the slots the distributed low
// map leaves free. The low band then keeps the same slots for every high-band
// size, so resizing the schedule never moves a slot between bands.
func spreadHighBitmap(slots uint32) string {
	var free []uint32
	for slot := uint32(0); slot < 32; slot++ {
		if distributedLowSlots&(1<<slot) == 0 {
			free = append(free, slot)
		}
	}
	if slots == 0 || slots > uint32(len(free)) {
		return ""
	}
	var mask uint32
	for i := uint32(0); i < slots; i++ {
		mask |= 1 << free[i*uint32(len(free))/slots]
	}
	var bitmap [4]byte
	binary.LittleEndian.PutUint32(bitmap[:], mask)
	return fmt.Sprintf("%x", bitmap)
}
