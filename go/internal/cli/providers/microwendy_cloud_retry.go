package providers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/clouddefaults"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Only connection setup is retried. Callers must send application commands
// after this returns, so a dropped reply can never replay a device operation.
func connectLiteCloudWithRetry(ctx context.Context, connect func(renew bool) error, delays []time.Duration) error {
	renew, renewed := false, false
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := connect(renew)
		renew = false
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt == len(delays) {
			return fmt.Errorf("Lite Cloud session setup failed after %d attempts: %w", attempt+1, err)
		}
		// Preserve the existing one-time leaf refresh for this specific Cloud
		// refusal. Other authentication and permission errors are terminal.
		if s := status.Convert(err); !renewed && s.Code() == codes.PermissionDenied && s.Message() == "invalid Lite principal request" {
			renew, renewed = true, true
			continue
		}
		if !retryableLiteCloudSetup(err) {
			return err
		}
		timer := time.NewTimer(delays[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func retryableLiteCloudSetup(err error) bool {
	// TunnelClosedError deliberately does not unwrap its gRPC status. Inspect
	// the broker's verdict before treating a closed pipe as transient.
	var closed *clouddefaults.TunnelClosedError
	if errors.As(err, &closed) {
		err = closed.Reason
	}
	if s, ok := status.FromError(err); ok {
		return s.Code() == codes.Unavailable || s.Code() == codes.DeadlineExceeded
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var networkError net.Error
	return errors.As(err, &networkError) && networkError.Timeout()
}
