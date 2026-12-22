package imagebuild

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
)

// BuildLock protects shared buildx builder setup across separate CLI processes.
// The legacy direct-to-registry Docker path holds it for the whole solve because
// that builder embeds a per-run registry address; reconfiguring or restarting
// it kills an in-flight build (issue #1017). The registry-agnostic OCI builder
// holds it only for discovery/bootstrap, then runs independent solves in
// parallel with isolated cache/layout state.
//
// Within a single process, concurrent setup calls share the lock via reference
// counting. Callers decide whether the returned handle covers setup alone or a
// full legacy solve.
var BuildLock = &ProcessBuildLock{}

type ProcessBuildLock struct {
	mu   sync.Mutex
	Refs int
	F    *os.File
}

// buildLockPath returns the path to the advisory lock file, creating its parent
// directory. The file lives alongside the buildx builder config in ~/.cache/wendy.
func buildLockPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("finding home directory: %w", err)
	}
	dir := filepath.Join(home, ".cache", "wendy")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("creating config directory: %w", err)
	}
	return filepath.Join(dir, "build.lock"), nil
}

// Acquire blocks until this process holds the cross-process build lock and
// returns a release function that must be called exactly once (typically via
// defer). Concurrent callers in the same process share one OS-level lock via
// reference counting; the lock is released to other processes only when the
// last in-process holder releases. If another process holds the lock, a
// "waiting for build lock" message is written to w and Acquire blocks until the
// lock is free or ctx is cancelled.
func (l *ProcessBuildLock) Acquire(ctx context.Context, w io.Writer) (func(), error) {
	l.mu.Lock()
	if l.Refs > 0 {
		l.Refs++
		l.mu.Unlock()
		return sync.OnceFunc(l.release), nil
	}

	path, err := buildLockPath()
	if err != nil {
		l.mu.Unlock()
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		l.mu.Unlock()
		return nil, fmt.Errorf("opening build lock %q: %w", path, err)
	}

	// Try once without blocking so we can tell the user we're waiting before we
	// stall on another process's build.
	locked, err := flock.TryLock(f)
	if err != nil {
		f.Close()
		l.mu.Unlock()
		return nil, fmt.Errorf("acquiring build lock: %w", err)
	}
	if !locked {
		fmt.Fprintln(w, "waiting for build lock (another build in progress)...")
		if err := cloudaccess.BlockLockFile(ctx, f); err != nil {
			f.Close()
			l.mu.Unlock()
			return nil, fmt.Errorf("acquiring build lock: %w", err)
		}
	}

	l.F = f
	l.Refs = 1
	l.mu.Unlock()
	return sync.OnceFunc(l.release), nil
}

// release drops one reference and frees the OS-level lock when the last
// in-process holder releases.
func (l *ProcessBuildLock) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.Refs == 0 {
		return
	}
	l.Refs--
	if l.Refs > 0 {
		return
	}
	if l.F != nil {
		_ = flock.Unlock(l.F)
		_ = l.F.Close()
		l.F = nil
	}
}
