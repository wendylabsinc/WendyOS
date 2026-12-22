package bootwatch

import (
	"context"
	"errors"
	"testing"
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
