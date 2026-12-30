package cloudaccess

import (
	"context"
	"os"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
)

// BlockLockFile polls for the OS lock until it is acquired or ctx is cancelled.
// Polling (rather than a blocking flock syscall) keeps the wait cancellable so
// Ctrl+C during "waiting for build lock" returns promptly.
func BlockLockFile(ctx context.Context, f *os.File) error {
	const pollInterval = 200 * time.Millisecond
	for {
		locked, err := flock.TryLock(f)
		if err != nil {
			return err
		}
		if locked {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}
