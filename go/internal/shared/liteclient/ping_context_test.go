package liteclient

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPingContextUnanswered(t *testing.T) {
	c, device := connectedOverPipe(t)
	go newDirectLink(device).recv(0) //nolint:errcheck // A board that never replies.
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := c.PingContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("PingContext returned %v, want deadline exceeded", err)
	}
	select {
	case <-c.Done():
		t.Fatal("a canceled ping closed the client")
	default:
	}
}
