package deploy_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
)

func TestProbeCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	err := deploy.WaitReady(ctx, time.Minute, func(ctx context.Context) error { cancel(); return ctx.Err() })
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	err = deploy.WaitReady(t.Context(), time.Millisecond, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
	if !errors.Is(err, deploy.ErrTimeout) {
		t.Fatal(err)
	}
}

func TestLatestDeploymentWaitsForCleanup(t *testing.T) {
	var w deploy.Watch
	started, release, finished, last := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	w.Trigger(t.Context(), func(ctx context.Context) { close(started); <-ctx.Done(); <-release; close(finished) })
	<-started
	w.Trigger(t.Context(), func(context.Context) { t.Error("superseded deploy ran") })
	w.Trigger(t.Context(), func(context.Context) {
		select {
		case <-finished:
		default:
			t.Error("cleanup still running")
		}
		close(last)
	})
	close(release)
	select {
	case <-last:
	case <-time.After(5 * time.Second):
		t.Fatal("deploy stalled")
	}
	w.Stop()
}
