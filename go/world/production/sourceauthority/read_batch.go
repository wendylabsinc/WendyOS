package sourceauthority

import (
	"context"
	"errors"
	"sync/atomic"

	bolt "go.etcd.io/bbolt"
)

type readBatchKey struct{}
type readBatch struct {
	store    *Store
	active   atomic.Bool
	flushed  bool // protected by Store.mu
	flushErr error
	calls    int
}

// WithReadBatch batches only physical-floor writes made by CurrentLease,
// AuthorizeDelegation and AuthorizeRecord. Every authorization and clock check
// still runs. The caller must hold its host identity/policy/lifecycle guard for
// this entire scope, including the durable flush; this store's gate only fences
// its own lease/floor mutations. The callback must not expose results, retain
// its context, mutate this store, or call Close. Call FlushReadBatch before the
// caller's final group freshness check. All exits, including cancellation,
// durably flush the greatest observed floor before returning; a failed flush
// faults the store.
func (s *Store) WithReadBatch(ctx context.Context, run func(context.Context) error) (err error) {
	if s == nil || ctx == nil || run == nil || ctx.Value(readBatchKey{}) != nil {
		return ErrDenied
	}
	s.readGate.Lock()
	defer s.readGate.Unlock()
	s.mu.Lock()
	err = s.begin(ctx)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	op := &readBatch{store: s}
	op.active.Store(true)
	defer func() {
		s.mu.Lock()
		op.active.Store(false)
		flushErr := s.flushReadBatchLocked(op)
		if s.faulted {
			flushErr = errors.Join(flushErr, ErrFaulted)
		}
		s.mu.Unlock()
		if flushErr != nil {
			err = errors.Join(err, flushErr)
		}
		if err == nil {
			err = ctx.Err()
		}
	}()
	err = run(context.WithValue(ctx, readBatchKey{}, op))
	if err == nil {
		err = ctx.Err()
	}
	return err
}

// FlushReadBatch seals deferral and persists the greatest observed physical
// interval without sampling a new time after that write. The enclosing read
// must then perform its final source/physical freshness check before output.
func (s *Store) FlushReadBatch(ctx context.Context) error {
	if s == nil || ctx == nil {
		return ErrDenied
	}
	op, ok := ctx.Value(readBatchKey{}).(*readBatch)
	if !ok || op.store != s || !op.active.Load() {
		return ErrDenied
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !op.active.Load() || op.flushed {
		return ErrDenied
	}
	err := s.flushReadBatchLocked(op)
	if s.faulted {
		err = errors.Join(err, ErrFaulted)
	}
	return err
}

func (s *Store) flushReadBatchLocked(op *readBatch) error {
	if op.flushed {
		return op.flushErr
	}
	op.flushed = true
	if s.observed.Earliest.IsZero() || s.observed == s.state.Physical {
		return nil
	}
	d := s.next()
	d.Physical = s.observed
	raw, err := storeBytes(d, s.cfg.MaxBytes)
	if err == nil {
		err = s.commit(func(tx *bolt.Tx) error { return tx.Bucket(bucket).Put(stateKey, raw) })
	}
	if err != nil {
		s.faulted = true
		op.flushErr = errors.Join(ErrFaulted, err)
		return op.flushErr
	}
	s.state = d
	return nil
}

// enterRead excludes another operation's batching context. Each method still
// takes mu, so same-operation concurrent reads are serialized and revalidated.
func (s *Store) enterRead(ctx context.Context) (func(), error) {
	if ctx == nil {
		return nil, ErrDenied
	}
	if value := ctx.Value(readBatchKey{}); value != nil {
		op, ok := value.(*readBatch)
		if !ok || op.store != s || !op.active.Load() {
			return nil, ErrDenied
		}
		return func() {}, nil
	}
	s.readGate.RLock()
	return s.readGate.RUnlock, nil
}

func (s *Store) beginRead(ctx context.Context) error {
	if err := s.begin(ctx); err != nil {
		return err
	}
	if value := ctx.Value(readBatchKey{}); value != nil {
		op, ok := value.(*readBatch)
		if !ok || op.store != s || !op.active.Load() || op.flushed {
			return ErrDenied
		}
	}
	return nil
}

func (s *Store) enterUnbatched(ctx context.Context) (func(), error) {
	if ctx == nil || ctx.Value(readBatchKey{}) != nil {
		return nil, ErrDenied
	}
	s.readGate.RLock()
	return s.readGate.RUnlock, nil
}

func (s *Store) persistRead(ctx context.Context, check func() error) error {
	value := ctx.Value(readBatchKey{})
	if value == nil {
		return s.persist(ctx, s.next(), check)
	}
	op, ok := value.(*readBatch)
	if !ok || op.store != s || !op.active.Load() || op.flushed || op.calls >= 4096 {
		return ErrDenied
	}
	op.calls++
	// Retain both checks formerly surrounding this method's durable write.
	// Only the floor write is deferred to the operation's read boundary.
	if err := check(); err != nil {
		return err
	}
	if err := check(); err != nil {
		s.faulted = true
		return errors.Join(ErrFaulted, err)
	}
	return nil
}
