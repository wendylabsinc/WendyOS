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

func TestPingContextBlockedSend(t *testing.T) {
	for _, queued := range []bool{false, true} {
		name := "peer never reads"
		if queued {
			name = "other writer holds lock"
		}
		t.Run(name, func(t *testing.T) {
			c, _ := connectedOverPipe(t)
			link := c.link.(*directLink)
			if queued {
				link.writeMu.Lock()
				defer link.writeMu.Unlock()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- c.PingContext(ctx) }()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("ping error = %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("ping remained blocked after deadline")
			}
			if !queued {
				select {
				case <-c.Done():
				case <-time.After(2 * time.Second):
					t.Fatal("blocked transport still open")
				}
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if len(c.subs) != 0 {
				t.Fatal("canceled ping retained a response subscription")
			}
			if queued && link.closed.Load() {
				t.Fatal("canceling a queued ping closed the connection")
			}
		})
	}
}
