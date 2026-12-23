package commands

import (
	"context"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/telemetry"
)

var logRetryStableAfter time.Duration
var noFollowFirstFrameWait = 10 * time.Second
var noFollowIdleGap time.Duration

// The CLI owns the gap warning, recovery instructions and a clean Ctrl-C exit.
func consumeLogStreamWithRetry(ctx context.Context, open telemetry.LogOpener, follow bool, handle func(*agentpb.StreamLogsResponse), notify func(string), delays []time.Duration) (telemetry.LogResult, error) {
	opts := telemetry.LogOptions{
		Follow:         follow,
		RetryDelays:    delays,
		StableAfter:    logRetryStableAfter,
		FirstFrameWait: noFollowFirstFrameWait,
		IdleGap:        noFollowIdleGap,
	}
	if notify != nil {
		opts.OnResume = func() { notify("Log connection restored.") }
		opts.OnRetry = func(attempt int) {
			notify(fmt.Sprintf("Log connection lost. Reconnecting to the same device (%d/%d); some logs may be missing.", attempt, len(delays)))
		}
	}
	result, err := telemetry.ReadLogs(ctx, open, opts, handle)
	if result.End == telemetry.LogCanceled {
		return result, nil
	}
	if result.RetryExhausted {
		return result, withNextSteps(err, "The log connection is still unavailable. Check the same device's connection before retrying; app state is unknown.")
	}
	return result, err
}

// agentRecentLogBatches is how many recent log batches a device agent keeps in
// memory and replays when no --tail is given (defaultMaxCachedLogs in the Go
// agent, maxCachedLogs in the Swift one; counted device-wide, before the app
// filter). It is the most a replay without --tail can hold.
const agentRecentLogBatches = 20

// noFollowHint explains a --no-follow run that printed nothing, or notes one
// that ended on the idle-gap guess rather than a definitive live frame with
// fewer batches than it could hold; it returns "" when there is nothing to say. Without it an empty result, exit 0,
// reads as "this app has no logs" when the agent may simply not have
// replayed any.
func noFollowHint(res telemetry.LogResult, tail int32) string {
	if res.End == telemetry.LogIdle && res.History > 0 {
		// A quiet app always ends on the gap, so only mention it when the
		// replay came up short of what it could hold: --tail N, or the
		// agent's cache without it. (Short can also just mean the app has
		// fewer stored logs; the note says "may".)
		replayMax := agentRecentLogBatches
		if tail > 0 {
			replayMax = int(tail)
		}
		if res.History < replayMax {
			return fmt.Sprintf("Replay ended after %s without new logs, with %d of up to %d batches; on a slow connection it may have been cut short.", res.IdleGap, res.History, replayMax)
		}
		return ""
	}
	if res.History > 0 || res.End == telemetry.LogCanceled {
		return ""
	}
	if tail <= 0 {
		return "No log history received. Pass --tail N to replay the last N stored log batches; " +
			"device agents released before 2026-08-19 replay history only with --tail."
	}
	msg := "No log history received"
	if res.End == telemetry.LogNoFrames {
		msg += fmt.Sprintf(" within %s", noFollowFirstFrameWait)
	}
	return msg + ": the app may have no stored logs matching the filters, the device may still be reading them, " +
		"or its agent predates log replay (released before 2026-05-22)."
}
