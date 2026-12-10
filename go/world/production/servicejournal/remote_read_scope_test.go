package servicejournal

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/world/internal/world"
)

func TestReadScopeFlushPrecedesFinalFreshnessAndNeverLeaksFailedResults(t *testing.T) {
	for _, mode := range []string{"current", "sample-expired", "lease-expired", "record-expired", "boundary-failed", "scope-exit-failed", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			f := remoteSetup(t)
			raw := f.raw(t)
			f.admitRemote(t, raw, world.Applied)
			f.authorityUntil = f.clock.w.Earliest.Add(2 * time.Second)
			if mode == "record-expired" {
				f.authorityUntil = f.clock.w.Earliest.Add(time.Hour)
			}
			f.authorizations = 0
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			failure := errors.New("durability boundary failed")
			scopes, boundaries := 0, 0
			scope := func(ctx context.Context, read func(context.Context) error) error {
				scopes++
				if f.r.base.mu.TryLock() {
					f.r.base.mu.Unlock()
					t.Fatal("scope acquired authority before journal lock")
				}
				err := read(ctx)
				if mode == "scope-exit-failed" {
					return errors.Join(err, failure)
				}
				return err
			}
			boundary := func(context.Context) error {
				boundaries++
				if f.authorizations != 2 {
					t.Fatalf("flush preceded repeated authority checks: %d", f.authorizations)
				}
				switch mode {
				case "sample-expired":
					f.sourceNow = f.request.Timing.SampleTime.Add(f.request.TTL)
				case "lease-expired":
					f.clock.advance(3 * time.Second)
				case "record-expired":
					f.clock.advance(11 * time.Minute)
				case "boundary-failed":
					return failure
				case "canceled":
					cancel()
				}
				return nil
			}
			out, err := f.r.SnapshotWithReadScope(ctx, scope, boundary)
			if scopes != 1 || boundaries != 1 {
				t.Fatal("missing scope or flush", scopes, boundaries)
			}
			switch mode {
			case "current":
				if err != nil || len(out) != 1 || !bytes.Equal(out[0].Envelope, raw) {
					t.Fatal("original changed", out, err)
				}
			case "boundary-failed", "scope-exit-failed":
				if !errors.Is(err, failure) || out != nil {
					t.Fatal("failure exposed records", out, err)
				}
			case "canceled":
				if !errors.Is(err, ErrFaulted) || ctx.Err() != context.Canceled || out != nil {
					t.Fatal("cancellation exposed records", out, err)
				}
			default:
				if err != nil || len(out) != 0 {
					t.Fatal("expiry during durable flush exposed stale records", out, err)
				}
			}
		})
	}
}

func TestReadScopeRequiresMatchingDurabilityBoundary(t *testing.T) {
	f := remoteSetup(t)
	f.admitRemote(t, f.raw(t), world.Applied)
	calls := 0
	scope := func(ctx context.Context, read func(context.Context) error) error { calls++; return read(ctx) }
	boundary := func(context.Context) error { calls++; return nil }
	if out, err := f.r.SnapshotWithReadScope(context.Background(), scope, nil); err == nil || out != nil {
		t.Fatal("scope without prefinal flush accepted", out, err)
	}
	if out, err := f.r.SnapshotWithReadScope(context.Background(), nil, boundary); err == nil || out != nil {
		t.Fatal("boundary without operation scope accepted", out, err)
	}
	if calls != 0 {
		t.Fatal("invalid hook pair was invoked", calls)
	}
}
