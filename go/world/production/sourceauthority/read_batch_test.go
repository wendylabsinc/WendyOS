package sourceauthority

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func batchFixture(t *testing.T) (*fixture, SignedLease) {
	t.Helper()
	f := setup(t)
	lease := f.lease(t)
	if err := f.remote.AcceptLease(background, lease); err != nil {
		t.Fatal(err)
	}
	return f, lease
}

func TestReadBatchPreservesChecksAndCommitsMaximumFloorOnce(t *testing.T) {
	f, lease := batchFixture(t)
	commits := 0
	commit := f.remote.commit
	f.remote.commit = func(fn func(*bolt.Tx) error) error { commits++; return commit(fn) }
	f.calls = 0
	f.hook = func() { f.clock.advance(time.Millisecond) }
	var saved context.Context
	err := f.remote.WithReadBatch(background, func(ctx context.Context) error {
		saved = ctx
		if _, e := f.remote.CurrentLease(ctx, SourceOf(f.scope)); e != nil {
			return e
		}
		if e := f.remote.AuthorizeDelegation(ctx, f.verified.Delegation, f.verified.Device); e != nil {
			return e
		}
		if e := f.remote.AuthorizeRecord(ctx, lease, f.verified); e != nil {
			return e
		}
		if commits != 0 || f.calls != 24 {
			t.Fatalf("checks=%d commits=%d", f.calls, commits)
		}
		if e := f.remote.FlushReadBatch(ctx); e != nil {
			return e
		}
		if commits != 1 {
			t.Fatal("no durable boundary")
		}
		if _, e := f.remote.CurrentLease(ctx, SourceOf(f.scope)); !errors.Is(e, ErrDenied) {
			t.Fatal("sealed token read", e)
		}
		return nil
	})
	if err != nil || commits != 1 || f.calls != 24 || f.remote.state.Physical != f.remote.observed {
		t.Fatal("batch floor/check mismatch", err, commits, f.calls)
	}
	if _, e := f.remote.CurrentLease(saved, SourceOf(f.scope)); !errors.Is(e, ErrDenied) {
		t.Fatal("retained token accepted", e)
	}
	cfg := f.remote.cfg
	f.remote.Close()
	f.clock.advance(-time.Millisecond)
	if reopened, e := Open(cfg); e == nil {
		reopened.Close()
		t.Fatal("restart accepted clock below completed batch floor")
	}
}

func TestReadBatchFailuresStillPersistObservedFloor(t *testing.T) {
	for _, kind := range []string{"callback", "cancel", "authority", "clock"} {
		t.Run(kind, func(t *testing.T) {
			f, _ := batchFixture(t)
			ctx, cancel := context.WithCancel(background)
			defer cancel()
			want := errors.New("callback failed")
			err := f.remote.WithReadBatch(ctx, func(ctx context.Context) error {
				f.clock.advance(time.Second)
				if _, e := f.remote.CurrentLease(ctx, SourceOf(f.scope)); e != nil {
					return e
				}
				switch kind {
				case "cancel":
					cancel()
					want = context.Canceled
					return ctx.Err()
				case "authority":
					f.clock.advance(time.Second)
					f.denied = true
					_, e := f.remote.CurrentLease(ctx, SourceOf(f.scope))
					want = ErrDenied
					return e
				case "clock":
					f.clock.mu.Lock()
					f.clock.fail = true
					f.clock.mu.Unlock()
					_, e := f.remote.CurrentLease(ctx, SourceOf(f.scope))
					want = ErrClock
					return e
				default:
					return want
				}
			})
			if !errors.Is(err, want) || f.remote.state.Physical != f.remote.observed {
				t.Fatal("failure lost maximum floor", err, want)
			}
			cfg := f.remote.cfg
			f.remote.Close()
			f.clock.mu.Lock()
			f.clock.fail = false
			f.clock.mu.Unlock()
			f.denied = false
			f.clock.advance(-time.Millisecond)
			if reopened, e := Open(cfg); e == nil {
				reopened.Close()
				t.Fatal("failure floor was not durable")
			}
		})
	}
}

func TestReadBatchTokensAndMutationsCannotCrossScope(t *testing.T) {
	f, lease := batchFixture(t)
	err := f.remote.WithReadBatch(background, func(ctx context.Context) error {
		if e := f.remote.WithReadBatch(ctx, func(context.Context) error { return nil }); !errors.Is(e, ErrDenied) {
			t.Fatal("nested batch accepted")
		}
		if _, e := f.origin.CurrentLease(ctx, SourceOf(f.scope)); !errors.Is(e, ErrDenied) {
			t.Fatal("foreign store accepted token")
		}
		if e := f.remote.AcceptLease(ctx, lease); !errors.Is(e, ErrDenied) {
			t.Fatal("mutation accepted batch token")
		}
		if _, e := f.remote.IssueLease(ctx, f.signer, LeaseRequest{f.record.Delegation, MaxLifetime}); !errors.Is(e, ErrDenied) {
			t.Fatal("signing accepted batch token")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestReadBatchBlocksOutputAndOtherOperationsUntilDurable(t *testing.T) {
	f, _ := batchFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	commit := f.remote.commit
	blocked := true
	f.remote.commit = func(fn func(*bolt.Tx) error) error {
		if blocked {
			blocked = false
			close(entered)
			<-release
		}
		return commit(fn)
	}
	done := make(chan error, 1)
	go func() {
		done <- f.remote.WithReadBatch(background, func(ctx context.Context) error {
			f.clock.advance(time.Second)
			_, e := f.remote.CurrentLease(ctx, SourceOf(f.scope))
			return e
		})
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("no floor commit")
	}
	other := make(chan error, 1)
	go func() { _, e := f.remote.CurrentLease(background, SourceOf(f.scope)); other <- e }()
	select {
	case <-done:
		t.Fatal("batch escaped blocked flush")
	case <-other:
		t.Fatal("unbatched read crossed active batch")
	case <-time.After(20 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(release) })
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if e := <-other; e != nil {
		t.Fatal(e)
	}
}

func TestReadBatchCommitFailureCannotBeIgnored(t *testing.T) {
	f, _ := batchFixture(t)
	f.remote.commit = func(func(*bolt.Tx) error) error { return errors.New("uncertain floor write") }
	err := f.remote.WithReadBatch(background, func(ctx context.Context) error {
		f.clock.advance(time.Second)
		if _, e := f.remote.CurrentLease(ctx, SourceOf(f.scope)); e != nil {
			return e
		}
		_ = f.remote.FlushReadBatch(ctx)
		return nil
	})
	if !errors.Is(err, ErrFaulted) || !f.remote.faulted {
		t.Fatal("ignored flush failure escaped", err)
	}
	if _, e := f.remote.CurrentLease(background, SourceOf(f.scope)); !errors.Is(e, ErrFaulted) {
		t.Fatal("uncertain store recovered", e)
	}
}

func TestReadBatchFaultCannotBeSwallowedByReadOmission(t *testing.T) {
	for _, kind := range []string{"clock", "last-policy-check"} {
		t.Run(kind, func(t *testing.T) {
			f, _ := batchFixture(t)
			err := f.remote.WithReadBatch(background, func(ctx context.Context) error {
				f.clock.advance(time.Second)
				if _, e := f.remote.CurrentLease(ctx, SourceOf(f.scope)); e != nil {
					return e
				}
				if kind == "clock" {
					f.clock.mu.Lock()
					f.clock.fail = true
					f.clock.mu.Unlock()
				} else {
					f.calls = 0
					f.hook = func() {
						if f.calls == 5 {
							f.denied = true
						}
					}
				}
				_, _ = f.remote.CurrentLease(ctx, SourceOf(f.scope))
				return nil // A higher-level reader may omit a refused candidate.
			})
			if !errors.Is(err, ErrFaulted) || !f.remote.faulted || f.remote.state.Physical != f.remote.observed {
				t.Fatal("fault was hidden by omission", err)
			}
		})
	}
}
