//go:build linux

package nanprovider

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
)

type nanSchedule struct {
	settings localmesh.NANSchedule
	detail   string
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
	highMap := nanScheduleMap(5000+5*high.Channel, 1+lowSlots, high.Slots)
	var combinedErr, lowErr error
	if low.Enabled && high.Enabled {
		combinedErr = run(ctx, "schedule", "map_id=1", lowMap, highMap)
		if combinedErr == nil {
			s.detail = fmt.Sprintf("channel %d (%d slots), channel %d (%d slots)", low.Channel, low.Slots, high.Channel, high.Slots)
			return nil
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
			return errors.Join(combinedErr, lowErr, err)
		}
		s.detail = fmt.Sprintf("channel %d (%d slots)", high.Channel, high.Slots)
		return nil
	}
	return errors.Join(combinedErr, lowErr, ctx.Err())
}

func nanScheduleMap(frequency, start, slots uint32) string {
	var bitmap [4]byte
	binary.LittleEndian.PutUint32(bitmap[:], ((1<<slots)-1)<<start)
	return fmt.Sprintf("%d:%x", frequency, bitmap)
}
