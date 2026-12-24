package telemetry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// LogOpener opens one read-only subscription using the provided context.
// Every call must target the same source. Recv must unblock on cancellation.
type LogOpener func(context.Context) (LogStream, error)

// AgentLogs binds a log subscription to a single agent. Set request.NoFollow
// for a replay. Keep the request unchanged until ReadLogs returns.
func AgentLogs(client pb.WendyTelemetryServiceClient, request *pb.StreamLogsRequest) LogOpener {
	return func(ctx context.Context) (LogStream, error) { return client.StreamLogs(ctx, request) }
}

// LogOptions controls one log subscription. The zero value reads history only.
// Callbacks run synchronously on the reading goroutine.
type LogOptions struct {
	Follow bool
	// RetryDelays limits retries per interruption to the supplied delays.
	// Only a live subscription interrupted by Unavailable is retried.
	RetryDelays []time.Duration
	// StableAfter resets the budget on a quiet connection (default 30s).
	StableAfter time.Duration
	// OnRetry receives a one-based attempt number. Logs can be lost between
	// streams because the agent has no cursor. OnResume signals resumed delivery.
	OnRetry  func(attempt int)
	OnResume func()
	// Older agents leave the subscription open after sending history. Allow
	// time for the initial disk scan, then adapt to pauses between batches.
	// Defaults are 10s for the first frame and 1.5s to 10s between frames.
	FirstFrameWait, IdleGap, MaxIdleGap time.Duration
}

// LogEnd identifies the event that ended a read.
type LogEnd int

const (
	LogStreamEnded LogEnd = iota // EOF or a terminal stream error
	LogCanceled
	LogLive     // the first live frame or heartbeat ended history
	LogIdle     // the adaptive idle timer elapsed during replay
	LogNoFrames // no first frame arrived before the deadline
)

// LogResult describes the end of the subscription. History counts replayed
// batches delivered to the consumer. IdleGap is the last replay idle timeout.
type LogResult struct {
	End            LogEnd
	History        int
	IdleGap        time.Duration
	RetryExhausted bool
}

func (o LogOptions) defaults() LogOptions {
	if o.FirstFrameWait <= 0 {
		o.FirstFrameWait = 10 * time.Second
	}
	if o.IdleGap <= 0 {
		o.IdleGap = 1500 * time.Millisecond
	}
	if o.MaxIdleGap <= 0 {
		o.MaxIdleGap = 10 * time.Second
	}
	if o.StableAfter <= 0 {
		o.StableAfter = 30 * time.Second
	}
	return o
}

func (o LogOptions) idleAfter(longest time.Duration) time.Duration {
	return max(o.IdleGap, min(3*longest, o.MaxIdleGap))
}

// ReadLogs delivers complete frames in order. Finite reads stop at the end
// of history and never retry. A resumed follow suppresses replay history once
// a frame has been delivered. Failures opening the first stream do not discard
// initial history. EOF is a normal end. Cancellation returns ctx.Err().
func ReadLogs(ctx context.Context, open LogOpener, options LogOptions, consume func(*pb.StreamLogsResponse)) (LogResult, error) {
	opts := options.defaults()
	var result LogResult
	delivered := false
	failures := 0
	for {
		if err := ctx.Err(); err != nil {
			result.End = LogCanceled
			return result, err
		}
		streamCtx, cancel := context.WithCancel(ctx)
		stream, err := open(streamCtx)
		if err != nil {
			err = fmt.Errorf("starting log stream: %w", err)
		} else if !opts.Follow {
			result, err = opts.replay(streamCtx, stream, consume)
		} else {
			started := time.Now()
			skipHistory := delivered
			err = Follow(streamCtx, stream, func(frame *pb.StreamLogsResponse) {
				// Repeated history on a flapping stream must not count as recovery.
				if skipHistory && frame.GetIsHistory() {
					return
				}
				if failures > 0 && opts.OnResume != nil {
					opts.OnResume()
				}
				failures = 0
				delivered = true
				if frame.GetIsHistory() {
					result.History++
				}
				consume(frame)
			})
			if time.Since(started) >= opts.StableAfter {
				failures = 0
			}
			err = logReadError(err)
		}
		cancel()
		if ctx.Err() != nil {
			result.End = LogCanceled
			return result, ctx.Err()
		}
		if err == nil || !opts.Follow || status.Code(err) != codes.Unavailable {
			return result, err
		}
		if failures >= len(opts.RetryDelays) {
			result.RetryExhausted = true
			return result, err
		}
		if opts.OnRetry != nil {
			opts.OnRetry(failures + 1)
		}
		timer := time.NewTimer(opts.RetryDelays[failures])
		failures++
		select {
		case <-ctx.Done():
			timer.Stop()
			result.End = LogCanceled
			return result, ctx.Err()
		case <-timer.C:
		}
	}
}

func logReadError(err error) error {
	if err == nil || errors.Is(err, io.EOF) {
		return nil
	}
	return fmt.Errorf("receiving logs: %w", err)
}

// Agents honoring NoFollow send EOF. Older agents send a contiguous burst
// followed by live frames or a heartbeat. Bound both an empty subscription
// and a stalled burst without imposing a deadline on a healthy replay.
func (o LogOptions) replay(ctx context.Context, stream LogStream, consume func(*pb.StreamLogsResponse)) (LogResult, error) {
	type frame struct {
		resp *pb.StreamLogsResponse
		err  error
	}
	frames := make(chan frame)
	go func() {
		for {
			resp, err := stream.Recv()
			select {
			case frames <- frame{resp, err}:
			case <-ctx.Done():
				return
			}
			if err != nil || !resp.GetIsHistory() {
				return
			}
		}
	}()
	var res LogResult
	var lastFrame time.Time
	var longestPause time.Duration
	idle := time.NewTimer(o.FirstFrameWait)
	defer idle.Stop()
	for {
		select {
		case <-ctx.Done():
			res.End = LogCanceled
			return res, ctx.Err()
		case <-idle.C:
			res.End = LogIdle
			if res.History == 0 {
				res.End = LogNoFrames
			}
			return res, nil
		case f := <-frames:
			if f.err != nil {
				return res, logReadError(f.err)
			}
			if !f.resp.GetIsHistory() {
				res.End = LogLive
				return res, nil
			}
			consume(f.resp)
			now := time.Now()
			if res.History > 0 {
				longestPause = max(longestPause, now.Sub(lastFrame))
			}
			lastFrame = now
			res.History++
			res.IdleGap = o.idleAfter(longestPause)
			idle.Reset(res.IdleGap)
		}
	}
}
