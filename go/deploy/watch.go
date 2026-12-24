package deploy

import (
	"context"
	"sync"
)

// Watch serializes deployments of a single target. Each change cancels the
// previous cycle and waits for its cleanup before starting the next one.
// Its zero value is ready for use.
type Watch struct {
	mu        sync.Mutex
	cancelCur context.CancelFunc
	doneCur   chan struct{}
}

// Trigger schedules the latest deployment. The callback must observe cancellation.
func (d *Watch) Trigger(parent context.Context, run func(context.Context)) {
	d.mu.Lock()
	if d.cancelCur != nil {
		d.cancelCur()
	}
	previousDone := d.doneCur
	runCtx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	d.cancelCur = cancel
	d.doneCur = done
	d.mu.Unlock()

	go func() {
		defer close(done)
		if previousDone != nil {
			// Always preserve the completion chain, even when this queued cycle is
			// itself superseded. Otherwise A may still be unwinding while canceled
			// B exits early and lets C mutate the same containers concurrently.
			<-previousDone
		}
		if runCtx.Err() != nil {
			return
		}
		defer cancel()
		run(runCtx)
	}()
}

// Stop cancels the current cycle and waits for all outstanding work.
func (d *Watch) Stop() {
	d.mu.Lock()
	cancel, done := d.cancelCur, d.doneCur
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}
