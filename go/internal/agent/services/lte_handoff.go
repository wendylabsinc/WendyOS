package services

import (
	"context"
	"errors"
	"io/fs"
	"sync"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"

	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"github.com/wendylabsinc/wendy/go/proto/gen/ltemodempb"
)

// LTE holds the device's LTE store for the current enrollment (WDY-4690) and
// serves it to the LTE app (LteModemHandoffService). nil store: not enrolled,
// or no encryption key yet; the binding reads NONE and every write is
// FAILED_PRECONDITION.
type LTE struct {
	ltemodempb.UnimplementedLteModemHandoffServiceServer

	configPath string
	logger     *zap.Logger

	// mu guards the holder; it is never held across stream I/O.
	mu            sync.Mutex
	principal     string
	store         *LTEStore
	lastOpenError string
	swapped       chan struct{} // closed and replaced when the store is swapped

	// watchMu guards epoch and watchers. epoch counts enrollment switches;
	// a watcher sends a binding only while marked as sending at the epoch
	// it read it in (see SetPrincipal).
	watchMu  sync.Mutex
	epoch    uint64
	watchers map[*lteWatcher]struct{}
}

type lteWatcher struct {
	closeConn func() // nil outside the System API socket
	sending   uint64 // the epoch of the binding being sent, 0: none
}

func NewLTE(configPath string, logger *zap.Logger) *LTE {
	return &LTE{configPath: configPath, logger: logger, swapped: make(chan struct{})}
}

// SetPrincipal names the enrolled device the store belongs to ("" when not
// enrolled). The store opens with that enrollment's encryption key once it
// exists.
//
// When it returns, no binding of the previous enrollment reaches an app
// any more: a watcher still sending one has its connection closed (the app
// reconnects and watches again), so a client that stopped reading cannot
// hold up an enrollment change or a reset.
func (l *LTE) SetPrincipal(principal string) {
	l.mu.Lock()
	if principal == l.principal {
		l.mu.Unlock()
		return
	}
	if l.store != nil {
		l.store.Retire() // waits for a write in progress, refuses later ones
	}
	l.principal, l.store, l.lastOpenError = principal, nil, ""
	close(l.swapped)
	l.swapped = make(chan struct{})
	l.watchMu.Lock()
	l.epoch++
	epoch := l.epoch
	l.mu.Unlock()
	for {
		inProcess := false
		for w := range l.watchers {
			if w.sending != 0 && w.sending <= epoch { // marked before the switch
				if w.closeConn == nil {
					inProcess = true
					continue
				}
				w.closeConn()
			}
		}
		l.watchMu.Unlock()
		if !inProcess {
			return
		}
		// ponytail: a watcher outside the socket (tests, in-process) has no
		// connection to close: wait for its send.
		time.Sleep(time.Millisecond)
		l.watchMu.Lock()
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
			l.lastOpenError = ""
		} else if !errors.Is(err, fs.ErrNotExist) && err.Error() != l.lastOpenError {
			l.logger.Warn("LTE credential store unavailable", zap.Error(err))
			l.lastOpenError = err.Error()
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
	case errors.Is(err, ErrLTEPrecondition), errors.Is(err, ErrLTEUnwrap):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, ErrLTEInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	}
	return status.Error(codes.Internal, "lte: the store could not be written")
}

func lteAssigned(ctx context.Context, principal string, st LTEState) bool {
	a, fromSocket := ctx.Value(lteAssignmentKey{}).(*cloudpbv2.DeviceAssignment)
	if !fromSocket {
		return true // in-process callers
	}
	return assignedLTEFactory(a, principal, st) != nil
}

func assignedLTEFactory(a *cloudpbv2.DeviceAssignment, principal string, st LTEState) *cloudpbv2.DeviceSecret {
	if st.Factory == nil || st.Grant == nil || a.GetDevice() != principal || a.GetAppId() != st.Grant.GetAppId() {
		return nil
	}
	for _, secret := range a.GetSecrets() {
		v := secret.GetValue()
		if v.GetAppId() == a.GetAppId() && v.GetName() == st.Factory.GetName() && v.GetVersion() == st.Factory.GetVersion() {
			return secret
		}
	}
	return nil
}

func (l *LTE) write(ctx context.Context, f func(*LTEStore) error) error {
	s := l.Store()
	if s == nil {
		return status.Error(codes.FailedPrecondition, "lte: no binding")
	}
	st := s.State()
	defer st.clear()
	if !lteAssigned(ctx, s.Principal(), st) {
		return status.Error(codes.FailedPrecondition, "LTE binding does not match the caller's secret assignment")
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
		FactorySecretName: c.Factory.GetName(), LearnedModem: c.Modem, ModemGeneration: c.ModemGen,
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
	w := &lteWatcher{closeConn: systemAPIConnCloser(stream.Context())}
	l.watchMu.Lock()
	if l.watchers == nil {
		l.watchers = map[*lteWatcher]struct{}{}
	}
	l.watchers[w] = struct{}{}
	l.watchMu.Unlock()
	defer func() {
		l.watchMu.Lock()
		delete(l.watchers, w)
		l.watchMu.Unlock()
	}()
	for {
		l.watchMu.Lock()
		epoch := l.epoch + 1 // +1: 0 means not sending
		l.watchMu.Unlock()
		s, swapped := l.current()
		var changed <-chan struct{}
		c := LTEState{}
		if s != nil {
			changed = s.Changed() // taken before the read, so no change is missed
			c = s.State()
			if !lteAssigned(stream.Context(), s.Principal(), c) {
				c.clear()
				c = LTEState{}
			}
		}
		// Send only to the launch the stream was opened from, still running:
		// a stop, an exit or a restart ends the stream before it sends again.
		if still := systemAPIStillLaunched(stream.Context()); still != nil && !still() {
			c.clear()
			return status.Error(codes.PermissionDenied, "lte: the caller's container is no longer running")
		}
		// Send only what was read in the current enrollment; SetPrincipal
		// closes the connection of a send it overtakes.
		l.watchMu.Lock()
		current := l.epoch+1 == epoch
		if current {
			w.sending = epoch
		}
		l.watchMu.Unlock()
		if !current {
			c.clear()
			continue
		}
		err := stream.Send(lteBinding(c))
		l.watchMu.Lock()
		w.sending = 0
		l.watchMu.Unlock()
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

func (l *LTE) BeginRotation(ctx context.Context, r *ltemodempb.BeginRotationRequest) (*ltemodempb.BeginRotationResponse, error) {
	return &ltemodempb.BeginRotationResponse{}, l.write(ctx, func(s *LTEStore) error {
		var factory []byte
		if a, fromSocket := ctx.Value(lteAssignmentKey{}).(*cloudpbv2.DeviceAssignment); fromSocket {
			st := s.State()
			secret := assignedLTEFactory(a, s.Principal(), st)
			st.clear()
			if secret == nil {
				return ErrLTEPrecondition
			}
			value, err := openAssignedSecret(a, secret, s.key)
			if err != nil {
				return ErrLTEUnwrap
			}
			defer clear(value)
			if !registrycrypto.ValidLTEPassword(value) {
				return ErrLTEUnwrap
			}
			factory = value
		}
		return s.BeginRotation(r.GetIntentId(), r.GetModemGeneration(), r.GetRotationId(), []byte(r.GetPassword()), factory)
	})
}

func (l *LTE) FinishRotation(ctx context.Context, r *ltemodempb.FinishRotationRequest) (*ltemodempb.FinishRotationResponse, error) {
	var committed bool
	switch r.GetOutcome() {
	case ltemodempb.FinishRotationRequest_OUTCOME_COMMITTED:
		committed = true
	case ltemodempb.FinishRotationRequest_OUTCOME_ABANDONED:
	default:
		return nil, status.Error(codes.InvalidArgument, "lte: outcome unspecified")
	}
	return &ltemodempb.FinishRotationResponse{}, l.write(ctx, func(s *LTEStore) error {
		return s.FinishRotation(r.GetIntentId(), r.GetModemGeneration(), r.GetRotationId(), committed, r.GetLoggedInModem())
	})
}

func (l *LTE) LearnModem(ctx context.Context, r *ltemodempb.LearnModemRequest) (*ltemodempb.LearnModemResponse, error) {
	var inv *LTEInventory
	if i := r.GetInventory(); i != nil {
		inv = &LTEInventory{Serial: i.GetSerial(), Manufacturer: i.GetManufacturer(), Model: i.GetModel(), FirmwareRevision: i.GetFirmwareRevision()}
	}
	var gen uint32
	err := l.write(ctx, func(s *LTEStore) (err error) {
		gen, err = s.LearnModem(r.GetIntentId(), r.GetModemGeneration(), r.GetModem(), r.GetReplace(), inv)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &ltemodempb.LearnModemResponse{ModemGeneration: gen}, nil
}

func (l *LTE) ReportState(ctx context.Context, r *ltemodempb.ReportStateRequest) (*ltemodempb.ReportStateResponse, error) {
	state := map[ltemodempb.LteReportedState]LTEModemState{
		ltemodempb.LteReportedState_LTE_REPORTED_STATE_NOT_FOUND:                 LTEModemNotFound,
		ltemodempb.LteReportedState_LTE_REPORTED_STATE_ROTATED:                   LTEModemRotated,
		ltemodempb.LteReportedState_LTE_REPORTED_STATE_FACTORY:                   LTEModemFactory,
		ltemodempb.LteReportedState_LTE_REPORTED_STATE_MISMATCH:                  LTEModemMismatch,
		ltemodempb.LteReportedState_LTE_REPORTED_STATE_FACTORY_PASSWORD_REJECTED: LTEModemFactoryPasswordRejected,
	}[r.GetState()]
	if state == 0 {
		return nil, status.Error(codes.InvalidArgument, "lte: state unspecified")
	}
	return &ltemodempb.ReportStateResponse{}, l.write(ctx, func(s *LTEStore) error {
		return s.ReportState(r.GetIntentId(), r.GetModemGeneration(), state, r.GetLoggedInModem())
	})
}
