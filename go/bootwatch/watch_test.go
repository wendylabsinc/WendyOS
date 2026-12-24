package bootwatch

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestCancellationAndIdentityNeverCountAsShutdown(t *testing.T) {
	refused := errors.New("wrong device")
	for _, reason := range []error{refused, context.Canceled} {
		ctx, cancel := context.WithCancel(t.Context())
		w := Watcher{Interval: time.Second, Wait: func(context.Context, time.Duration) error { return nil },
			Probe: func(context.Context) (*uint64, bool, error) {
				if reason == context.Canceled {
					cancel()
					return nil, false, nil
				}
				return nil, false, refused
			}}
		err := w.Shutdown(ctx, time.Now(), time.Minute)
		cancel()
		if !errors.Is(err, reason) {
			t.Fatalf("got %v, want %v", err, reason)
		}
	}
}

func TestProbeBoundedByRemainingTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		called := false
		w := Watcher{Interval: time.Second, Probe: func(ctx context.Context) (*uint64, bool, error) {
			called = true
			<-ctx.Done()
			return nil, false, ctx.Err()
		}}
		_, err := w.NewBoot(ctx, start.Add(-2*time.Second), 5*time.Second)
		if !called || !errors.Is(err, ErrSameBoot) || time.Since(start) != 3*time.Second {
			t.Fatalf("probe called=%v, error=%v, elapsed=%s", called, err, time.Since(start))
		}
	})
}

func TestObservationDeadline(t *testing.T) {
	start := time.Unix(100, 0)
	now := start.Add(2 * time.Second)
	w := Watcher{Interval: time.Minute, Now: func() time.Time { return now },
		Wait: func(ctx context.Context, d time.Duration) error {
			if _, ok := ctx.Deadline(); !ok {
				t.Fatal("unbounded wait")
			}
			now = now.Add(d)
			return nil
		},
		Probe: func(context.Context) (*uint64, bool, error) {
			t.Fatal("probe after timeout")
			return nil, false, nil
		}}
	const timeout = 5 * time.Second
	if err := w.Shutdown(t.Context(), start, timeout); !errors.Is(err, ErrSameBoot) || !now.Equal(start.Add(timeout)) {
		t.Fatalf("ended at %v with %v", now, err)
	}

	w.Interval = time.Second
	for _, shutdown := range []bool{false, true} {
		now = start
		w.Probe = func(context.Context) (*uint64, bool, error) {
			now = now.Add(timeout)
			return new(uint64), !shutdown, nil
		}
		if _, err := w.observe(t.Context(), start, timeout, shutdown); !errors.Is(err, ErrSameBoot) {
			t.Fatalf("late result for shutdown=%v: %v", shutdown, err)
		}
	}
}
