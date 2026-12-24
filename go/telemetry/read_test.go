package telemetry

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAdaptiveIdleGap(t *testing.T) {
	cases := []struct{ longest, want time.Duration }{
		{0, 1500 * time.Millisecond},                      // a fast burst: the floor
		{400 * time.Millisecond, 1500 * time.Millisecond}, // 3x is still under the floor
		{time.Second, 3 * time.Second},                    // a slow link: 3x its longest pause
		{5 * time.Second, 10 * time.Second},               // capped
	}
	for _, tc := range cases {
		if got := (LogOptions{}).defaults().idleAfter(tc.longest); got != tc.want {
			t.Errorf("adaptiveIdleGap(%s) = %s, want %s", tc.longest, got, tc.want)
		}
	}
}

type logReceiver func() (*pb.StreamLogsResponse, error)

func (read logReceiver) Recv() (*pb.StreamLogsResponse, error) { return read() }

func TestReadLogsRepeatedHistoryDoesNotResetBudget(t *testing.T) {
	var calls, received, resumed int
	var retries []int
	var contexts []context.Context
	open := func(ctx context.Context) (LogStream, error) {
		calls++
		contexts = append(contexts, ctx)
		if calls > 3 {
			t.Fatal("unbounded retry")
		}
		first := true
		return logReceiver(func() (*pb.StreamLogsResponse, error) {
			if first {
				first = false
				return &pb.StreamLogsResponse{IsHistory: true}, nil
			}
			return nil, status.Error(codes.Unavailable, "lost")
		}), nil
	}
	opts := LogOptions{Follow: true, RetryDelays: []time.Duration{0, 0}, OnRetry: func(attempt int) { retries = append(retries, attempt) }, OnResume: func() { resumed++ }}
	result, err := ReadLogs(t.Context(), open, opts, func(*pb.StreamLogsResponse) { received++ })
	if status.Code(err) != codes.Unavailable || !result.RetryExhausted || received != 1 || result.History != 1 || resumed != 0 || !slices.Equal(retries, []int{1, 2}) {
		t.Fatalf("result=%+v, received=%d, resumed=%d, retries=%v, err=%v", result, received, resumed, retries, err)
	}
	for _, ctx := range contexts {
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Error("stream context still active")
		}
	}
}

func TestReadLogsIdleCancelsBlockedReceiver(t *testing.T) {
	stopped := make(chan struct{})
	open := func(ctx context.Context) (LogStream, error) {
		return logReceiver(func() (*pb.StreamLogsResponse, error) { defer close(stopped); <-ctx.Done(); return nil, ctx.Err() }), nil
	}
	result, err := ReadLogs(t.Context(), open, LogOptions{FirstFrameWait: time.Millisecond}, func(*pb.StreamLogsResponse) { t.Fatal("unexpected frame") })
	if err != nil || result.End != LogNoFrames {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("idle receiver was not canceled")
	}
}

func TestReadLogsFollowResumesAtLiveFrames(t *testing.T) {
	var attempts, resumed, received int
	open := func(ctx context.Context) (LogStream, error) {
		attempts++
		seq := []bool{true, false}
		return logReceiver(func() (*pb.StreamLogsResponse, error) {
			if len(seq) > 0 {
				history := seq[0]
				seq = seq[1:]
				return &pb.StreamLogsResponse{IsHistory: history}, nil
			}
			if attempts == 1 {
				return nil, status.Error(codes.Unavailable, "lost")
			}
			return nil, io.EOF
		}), nil
	}
	result, err := ReadLogs(t.Context(), open, LogOptions{Follow: true, RetryDelays: []time.Duration{0}, OnResume: func() { resumed++ }}, func(*pb.StreamLogsResponse) { received++ })
	if err != nil || received != 3 || resumed != 1 || attempts != 2 || result.End != LogStreamEnded {
		t.Fatalf("result=%+v, attempts=%d, received=%d, resumed=%d, err=%v", result, attempts, received, resumed, err)
	}
}

func TestReadLogsCanceledBeforeOpen(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := ReadLogs(ctx, func(context.Context) (LogStream, error) { t.Fatal("opened after cancellation"); return nil, nil }, LogOptions{}, nil)
	if !errors.Is(err, context.Canceled) || result.End != LogCanceled {
		t.Fatalf("result=%+v, err=%v", result, err)
	}
}
