package services

import (
	"context"
	"errors"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/proto/gen/ltemodempb"
)

// LTE holds the device's LTE store for the current enrollment (WDY-4690) and
// serves it to the LTE app (LteModemHandoffService). nil store: not enrolled,
// or no encryption key yet; the binding reads NONE and every write is
// FAILED_PRECONDITION.
type LTE struct {
	ltemodempb.UnimplementedLteModemHandoffServiceServer

	configPath string

	// mu is held for reading while a binding is read and sent, so no stream
	// sends a retired enrollment's binding after SetPrincipal returns.
	mu        sync.RWMutex
	principal string

	watchMu  sync.Mutex
	watchers map[*int]func() // live WatchBinding streams' connection closers
	store    *LTEStore
	swapped  chan struct{} // closed and replaced when the store is swapped
}

func NewLTE(configPath string) *LTE {
	return &LTE{configPath: configPath, swapped: make(chan struct{})}
}

// SetPrincipal names the enrolled device the store belongs to ("" when not
// enrolled). The store opens with that enrollment's encryption key once it
// exists.
func (l *LTE) SetPrincipal(principal string) {
	l.lockAgainstWatchers()
	defer l.mu.Unlock()
	if principal == l.principal {
		return
	}
	if l.store != nil {
		l.store.Retire() // waits for a write in progress, refuses later ones
	}
	l.principal, l.store = principal, nil
	close(l.swapped)
	l.swapped = make(chan struct{})
}

// lockAgainstWatchers takes mu for writing. A watcher holds it for reading
// while it sends; one whose app stopped reading can block there for good,
// so after a short wait every live watcher's connection is closed, which
// ends its send (the app reconnects and watches again).
func (l *LTE) lockAgainstWatchers() {
	deadline := time.Now().Add(100 * time.Millisecond)
	for !l.mu.TryLock() {
		if time.Now().After(deadline) {
			l.watchMu.Lock()
			for _, closeConn := range l.watchers {
				closeConn()
			}
			l.watchMu.Unlock()
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Store is the current enrollment's store, nil when there is none yet (not
// enrolled, or its encryption key is not created yet).
func (l *LTE) Store() *LTEStore {
	s, _ := l.current()
	return s
}

func (l *LTE) current() (*LTEStore, <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.store == nil && l.principal != "" {
		if s, err := OpenLTEStore(l.configPath, l.principal); err == nil {
			l.store = s
			close(l.swapped)
			l.swapped = make(chan struct{})
		}
	}
	return l.store, l.swapped
}

// lteStatus maps a store error to the handoff's codes. Messages never carry
// a password.
func lteStatus(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrLTEPrecondition):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, ErrLTEInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	}
	return status.Error(codes.Internal, "lte: the store could not be written")
}

func (l *LTE) write(f func(*LTEStore) error) error {
	s := l.Store()
	if s == nil {
		return status.Error(codes.FailedPrecondition, "lte: no binding")
	}
	return lteStatus(f(s))
}

// lteBinding is the handoff view of the store: passwords in plaintext, for
// the LTE app's socket only.
func lteBinding(c LTEState) *ltemodempb.LteBinding {
	if c.IntentID == "" {
		return &ltemodempb.LteBinding{State: ltemodempb.LteBinding_STATE_NONE}
	}
	b := &ltemodempb.LteBinding{
		State: ltemodempb.LteBinding_STATE_CURRENT, IntentId: c.IntentID, IntentRevision: c.Revision,
		FactoryPassword: string(c.Factory), LearnedModem: c.Modem, ModemGeneration: c.ModemGen,
		RotatedPassword: string(c.Rotated), RotatedModemGeneration: c.RotatedModemGen,
	}
	if p := c.Pending; p != nil {
		b.Pending = &ltemodempb.PendingRotation{RotationId: p.RotationID, Password: string(p.Password), ModemGeneration: p.ModemGen}
	}
	return b
}

// WatchBinding sends the binding now and after every change, until the
// stream ends (the app goes, or its access is revoked: see the System API
// socket's stream interceptor).
func (l *LTE) WatchBinding(_ *ltemodempb.WatchBindingRequest, stream ltemodempb.LteModemHandoffService_WatchBindingServer) error {
	if closeConn := systemAPIConnCloser(stream.Context()); closeConn != nil {
		key := new(int)
		l.watchMu.Lock()
		if l.watchers == nil {
			l.watchers = map[*int]func(){}
		}
		l.watchers[key] = closeConn
		l.watchMu.Unlock()
		defer func() {
			l.watchMu.Lock()
			delete(l.watchers, key)
			l.watchMu.Unlock()
		}()
	}
	for {
		s, swapped := l.current()
		var changed <-chan struct{}
		c := LTEState{}
		l.mu.RLock() // held while sending: see lockAgainstWatchers
		if l.store != s {
			l.mu.RUnlock()
			continue // switched since current(): read again
		}
		if s != nil {
			changed = s.Changed() // taken before the read, so no change is missed
			c = s.State()
		}
		err := stream.Send(lteBinding(c))
		l.mu.RUnlock()
		c.clear()
		if err != nil {
			return err
		}
		select {
		case <-stream.Context().Done():
			return status.FromContextError(stream.Context().Err()).Err()
		case <-changed:
		case <-swapped:
		}
	}
}

func (l *LTE) BeginRotation(_ context.Context, r *ltemodempb.BeginRotationRequest) (*ltemodempb.BeginRotationResponse, error) {
	return &ltemodempb.BeginRotationResponse{}, l.write(func(s *LTEStore) error {
		return s.BeginRotation(r.GetIntentId(), r.GetModemGeneration(), r.GetRotationId(), []byte(r.GetPassword()))
	})
}

func (l *LTE) FinishRotation(_ context.Context, r *ltemodempb.FinishRotationRequest) (*ltemodempb.FinishRotationResponse, error) {
	var committed bool
	switch r.GetOutcome() {
	case ltemodempb.FinishRotationRequest_OUTCOME_COMMITTED:
		committed = true
	case ltemodempb.FinishRotationRequest_OUTCOME_ABANDONED:
	default:
		return nil, status.Error(codes.InvalidArgument, "lte: outcome unspecified")
	}
	return &ltemodempb.FinishRotationResponse{}, l.write(func(s *LTEStore) error {
		return s.FinishRotation(r.GetIntentId(), r.GetModemGeneration(), r.GetRotationId(), committed, r.GetLoggedInModem())
	})
}

func (l *LTE) LearnModem(_ context.Context, r *ltemodempb.LearnModemRequest) (*ltemodempb.LearnModemResponse, error) {
	var inv *LTEInventory
	if i := r.GetInventory(); i != nil {
		inv = &LTEInventory{Serial: i.GetSerial(), Manufacturer: i.GetManufacturer(), Model: i.GetModel(), FirmwareRevision: i.GetFirmwareRevision()}
	}
	var gen uint32
	err := l.write(func(s *LTEStore) (err error) {
		gen, err = s.LearnModem(r.GetIntentId(), r.GetModemGeneration(), r.GetModem(), r.GetReplace(), inv)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &ltemodempb.LearnModemResponse{ModemGeneration: gen}, nil
}

func (l *LTE) ReportState(_ context.Context, r *ltemodempb.ReportStateRequest) (*ltemodempb.ReportStateResponse, error) {
	state := map[ltemodempb.LteReportedState]LTEModemState{
		ltemodempb.LteReportedState_LTE_REPORTED_STATE_NOT_FOUND: LTEModemNotFound,
		ltemodempb.LteReportedState_LTE_REPORTED_STATE_FACTORY:   LTEModemFactory,
		ltemodempb.LteReportedState_LTE_REPORTED_STATE_MISMATCH:  LTEModemMismatch,
	}[r.GetState()]
	if state == 0 {
		return nil, status.Error(codes.InvalidArgument, "lte: state unspecified")
	}
	return &ltemodempb.ReportStateResponse{}, l.write(func(s *LTEStore) error {
		return s.ReportState(r.GetIntentId(), r.GetModemGeneration(), state)
	})
}
