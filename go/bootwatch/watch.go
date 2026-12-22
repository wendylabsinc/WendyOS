// Package bootwatch observes a previously requested restart without issuing
// mutating commands or owning credentials, discovery or retry UI.
package bootwatch

import (
	"context"
	"errors"
	"time"
)

var (
	ErrSameBoot       = errors.New("device still answering from previous boot")
	ErrOffline        = errors.New("device did not return")
	ErrUnexpectedBoot = errors.New("device resumed its OS during recovery")
)

// Probe reconnects to the same verified identity and reports device uptime
// if available. Return online=false only on an unreachable target. An identity
// mismatch must return an error, which always stops polling immediately.
type Probe func(context.Context) (seconds *uint64, online bool, err error)

// Watcher waits for a changed boot or observed shutdown. Probe must honor ctx.
// Now and Wait may be supplied by callers with a virtual clock.
type Watcher struct {
	Probe    Probe
	Interval time.Duration
	Now      func() time.Time
	Wait     func(context.Context, time.Duration) error
}

func (w Watcher) NewBoot(ctx context.Context, requestedAt time.Time, timeout time.Duration) (*uint64, error) {
	return w.observe(ctx, requestedAt, timeout, false)
}

// Shutdown observes loss of connectivity only. This cannot prove that the
// device actually reached recovery mode.
func (w Watcher) Shutdown(ctx context.Context, requestedAt time.Time, timeout time.Duration) error {
	_, err := w.observe(ctx, requestedAt, timeout, true)
	return err
}

func (w Watcher) observe(ctx context.Context, start time.Time, timeout time.Duration, shutdown bool) (*uint64, error) {
	if w.Probe == nil || timeout <= 0 || w.Interval <= 0 {
		return nil, errors.New("positive timeout, interval and uptime probe required")
	}
	if w.Now == nil {
		w.Now = time.Now
	}
	if w.Wait == nil {
		w.Wait = func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
				return nil
			}
		}
	}
	lost := false
	for {
		if err := w.Wait(ctx, w.Interval); err != nil {
			return nil, err
		}
		// Measure elapsed before the probe so a slow reply cannot establish a new boot.
		elapsed := w.Now().Sub(start)
		up, online, err := w.Probe(ctx)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch {
		case !online:
			if shutdown {
				return nil, nil
			}
			lost = true
		case up != nil && elapsed > 0 && *up <= uint64(elapsed/time.Second) && time.Duration(*up)*time.Second < elapsed:
			if shutdown {
				return nil, ErrUnexpectedBoot
			}
			return up, nil
		case up == nil && lost:
			return nil, nil
		}
		if elapsed >= timeout {
			if lost {
				return nil, ErrOffline
			}
			return nil, ErrSameBoot
		}
	}
}
