package backend

import "sync"

// An application has one ordered event queue. Its owner dispatches events by
// session and stream. Preview handles have separate queues and lifetimes.
type eventReader struct {
	mu      sync.Mutex
	id      uint64
	ready   chan struct{}
	closed  bool
	done    chan struct{}
	next    Event
	hasNext bool
}

// EventReaderCreate reserves the application queue until cancellation or
// Shutdown. Account and device changes leave the host's reader running.
// Returns zero if another reader owns the queue or the host has shut down.
func (b *Backend) EventReaderCreate() uint64 {
	r := &b.reader
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.ready != nil {
		return 0
	}
	r.id++
	r.ready = make(chan struct{}, 1)
	return r.id
}

// Wake the reader without blocking a producer on the consumer. Notifications
// can coalesce because the queue, never this signal, holds the actual events.
func (r *eventReader) notify() {
	r.mu.Lock()
	defer r.mu.Unlock()
	select {
	case r.ready <- struct{}{}:
	default:
	}
}

// EventReaderWait blocks until a batch is ready or this reader retires. A
// cancelled native task can leave before Read without consuming any events.
func (b *Backend) EventReaderWait(id uint64) bool {
	r := &b.reader
	for {
		r.mu.Lock()
		ready := r.ready
		active := ready != nil && id == r.id
		available := active && b.eventAvailable()
		r.mu.Unlock()
		if !active || available {
			return active
		}
		<-ready
	}
}

// eventAvailable holds the first readable event across waits and reader
// replacement. Recheck the login attempt at Read, since it may have changed
// since Wait. The caller holds reader.mu.
func (b *Backend) eventAvailable() bool {
	r := &b.reader
	for {
		if !r.hasNext {
			select {
			case r.next = <-b.events:
				r.hasNext = true
			default:
				return false
			}
		}
		if r.next.loginAttempt == 0 || r.next.loginAttempt == b.loginAttempt.Load() {
			return true
		}
		// Browser URLs and errors belong to one attempt. A successful save
		// changes the shared account store even if its browser has retired.
		if r.next.Kind == EventLoginDone {
			r.next = Event{Kind: EventAccountChanged}
			return true
		}
		r.next, r.hasNext = Event{}, false
	}
}

// EventReaderRead drains up to 32 queued events in order. A stale reader
// cannot take events belonging to a replacement reader.
func (b *Backend) EventReaderRead(id uint64) []Event {
	r := &b.reader
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ready == nil || id != r.id {
		return []Event{}
	}
	return b.drainEvents([]Event{})
}

// EventReaderNext returns an empty batch only when the reader retires.
// A login can be superseded between wait and read, filtering an entire batch.
func (b *Backend) EventReaderNext(id uint64) []Event {
	for b.EventReaderWait(id) {
		if batch := b.EventReaderRead(id); len(batch) != 0 {
			return batch
		}
	}
	return []Event{}
}

// EventReaderCancel wakes a pending wait and immediately releases ownership.
// A delayed cancellation from the previous owner is harmless.
func (b *Backend) EventReaderCancel(id uint64) {
	r := &b.reader
	r.mu.Lock()
	defer r.mu.Unlock()
	if id == r.id {
		r.retire()
	}
}

func (r *eventReader) retire() {
	if r.ready != nil {
		close(r.ready)
		r.ready = nil
	}
}

func (r *eventReader) shutdownSignal() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done == nil {
		r.done = make(chan struct{})
		if r.closed {
			close(r.done)
		}
	}
	return r.done
}

func (r *eventReader) shutdown() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done != nil && !r.closed {
		close(r.done)
	}
	r.closed = true
	r.retire()
}
