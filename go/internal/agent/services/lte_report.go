package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wendylabsinc/wendy/go/internal/agent/devicesign"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// LTEReporter makes and sends the device's LTE reports (WDY-4690): one
// LteModemReport per reportable change, kept unsigned in the sealed store;
// signed afresh (nonce, iat, expiry) at every send. Offline it keeps the
// newest unsent report; nothing is lost while it waits.
type LTEReporter struct {
	logger *zap.Logger
	lte    *LTE
	retry  time.Duration
	now    func() time.Time
	dial   func(cloudURL, certPEM, keyPEM, chainPEM string) (grpc.ClientConnInterface, io.Closer, error)
	// pull asks the postbox for a pull: an ABORTED report means a newer
	// revision is waiting there.
	pull func()

	mu                                  sync.Mutex
	cloudURL, certPEM, keyPEM, chainPEM string
	identityChanged                     chan struct{}
}

func NewLTEReporter(logger *zap.Logger, lte *LTE, pull func()) *LTEReporter {
	return &LTEReporter{
		logger: logger, lte: lte, pull: pull, retry: 30 * time.Second, now: time.Now,
		dial:            dialDeviceCloud,
		identityChanged: make(chan struct{}, 1),
	}
}

// lteCertPrincipal is the device SPIFFE URI of certPEM, "" if none.
func lteCertPrincipal(certPEM string) string {
	leaf, err := storedDeviceLeaf(certPEM)
	if err != nil {
		return ""
	}
	principal, _ := certs.TenantPrincipalFromCert(leaf)
	if id, err := certs.ParsePrincipal(principal); err != nil || principal != certs.DeviceSPIFFEURI(id.TenantUUID, id.EntityID) {
		return ""
	}
	return principal
}

// UpdateIdentity swaps the device identity and the store it reports for;
// empty values: not enrolled.
func (r *LTEReporter) UpdateIdentity(cloudURL, certPEM, keyPEM, chainPEM string) {
	principal := ""
	if keyPEM != "" {
		principal = lteCertPrincipal(certPEM)
	}
	r.lte.SetPrincipal(principal)
	r.mu.Lock()
	r.cloudURL, r.certPEM, r.keyPEM, r.chainPEM = cloudURL, certPEM, keyPEM, chainPEM
	r.mu.Unlock()
	select {
	case r.identityChanged <- struct{}{}:
	default:
	}
}

// Run builds and sends reports until ctx ends. A failure is retried with
// jittered backoff; it never stops the agent.
func (r *LTEReporter) Run(ctx context.Context) {
	failures := 0
	for {
		s, swapped := r.lte.current()
		var changed <-chan struct{}
		var retry <-chan time.Time
		if s != nil {
			changed = s.Changed()
			if err := r.flush(ctx, s); err != nil && ctx.Err() == nil {
				failures++
				wait := min(r.retry<<min(failures-1, 6), 30*time.Minute)
				wait = wait/2 + rand.N(wait/2+1)
				r.logger.Warn("LTE report not sent; retrying", zap.String("event", "lte_report_retry"),
					zap.Duration("retry_in", wait), zap.Error(err))
				retry = time.After(wait)
			} else {
				failures = 0
			}
		} else {
			retry = time.After(r.retry) // the store opens once the encryption key exists
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-swapped:
		case <-r.identityChanged:
			failures = 0
		case <-retry:
		}
	}
}

type lteReportSession struct {
	signer *devicesign.Signer
	conn   grpc.ClientConnInterface
	closer io.Closer
}

func (r *LTEReporter) connect(s *LTEStore, session *lteReportSession) error {
	if session.conn != nil {
		return nil
	}
	r.mu.Lock()
	cloudURL, certPEM, keyPEM, chainPEM := r.cloudURL, r.certPEM, r.keyPEM, r.chainPEM
	r.mu.Unlock()
	if certPEM == "" || keyPEM == "" || lteCertPrincipal(certPEM) != s.Principal() {
		return errors.New("no device identity for the store's enrollment")
	}
	signer, err := devicesign.New(certPEM, keyPEM)
	if err != nil {
		return err
	}
	conn, closer, err := r.dial(cloudURL, certPEM, keyPEM, chainPEM)
	if err != nil {
		return err
	}
	session.signer, session.conn, session.closer = signer, conn, closer
	return nil
}

func (r *LTEReporter) flush(ctx context.Context, s *LTEStore) error {
	var session lteReportSession
	defer func() {
		if session.closer != nil {
			_ = session.closer.Close()
		}
	}()
	return errors.Join(r.step(ctx, s, &session), r.writeSecret(ctx, s, &session))
}

func lteSendContext(ctx context.Context, s *LTEStore, current func() bool) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			changed := s.Changed()
			if !current() {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-changed:
			}
		}
	}()
	return ctx, func() {
		cancel()
		<-done
	}
}

// step queues the owed report, then sends the queued one.
func (r *LTEReporter) step(ctx context.Context, s *LTEStore, session *lteReportSession) error {
	if basis, st, owed := s.NextReport(); owed {
		payload, err := r.build(s, basis, st)
		st.clear()
		if err != nil {
			return err
		}
		if err := s.QueueReport(basis, payload); err != nil && !errors.Is(err, ErrLTEPrecondition) {
			return err
		} // a stale basis: the next change builds again
	}
	intentID, seq, payload := s.QueuedReport()
	if payload == nil {
		return nil
	}
	if err := r.connect(s, session); err != nil {
		return err
	}
	signed, err := session.signer.SignPayload(cloudpbv2.DeviceLteService_ReportLteModem_FullMethodName, "wendycloud.v2.LteModemReport", payload, uuid.NewString())
	if err != nil {
		return err
	}
	// Sent only while this report is still the store's queued one: a removal,
	// a newer revision or the enrollment's end while dialing or waiting
	// cancels it.
	stillQueued := func() bool {
		i, q, p := s.QueuedReport()
		return r.lte.Store() == s && i == intentID && q == seq && bytes.Equal(p, payload)
	}
	callCtx, cancel := lteSendContext(ctx, s, stillQueued)
	defer cancel()
	if !stillQueued() {
		return nil
	}
	_, err = cloudpbv2.NewDeviceLteServiceClient(session.conn).ReportLteModem(callCtx, signed)
	if !stillQueued() {
		return nil // nothing more to do for it
	}
	switch status.Code(err) {
	case codes.OK, codes.FailedPrecondition: // taken, or Cloud holds a newer one
		r.logger.Info("LTE report delivered", zap.String("event", "lte_report_sent"), zap.Uint64("sequence", seq), zap.String("code", status.Code(err).String()))
		return s.ReportDone(intentID, seq)
	case codes.Aborted: // a newer revision waits in the postbox
		if r.pull != nil {
			r.pull()
		}
	}
	// Kept for every other answer, PERMISSION_DENIED included (clock skew, a
	// reused nonce or authentication can cause it).
	return fmt.Errorf("report %d: %w", seq, err)
}

var lteWireState = map[LTEModemState]cloudpbv2.LteModemState{
	LTEModemNotFound:                cloudpbv2.LteModemState_LTE_MODEM_STATE_NOT_FOUND,
	LTEModemFactory:                 cloudpbv2.LteModemState_LTE_MODEM_STATE_FACTORY,
	LTEModemRotated:                 cloudpbv2.LteModemState_LTE_MODEM_STATE_ROTATED,
	LTEModemReplaced:                cloudpbv2.LteModemState_LTE_MODEM_STATE_REPLACED,
	LTEModemMismatch:                cloudpbv2.LteModemState_LTE_MODEM_STATE_MISMATCH,
	LTEModemFactoryPasswordRejected: cloudpbv2.LteModemState_LTE_MODEM_STATE_FACTORY_PASSWORD_REJECTED,
}

// build signs no secret material into inventory, only its committed scope.
func (r *LTEReporter) build(s *LTEStore, basis LTEReportBasis, st LTEState) ([]byte, error) {
	principal := s.Principal()
	id, err := certs.ParsePrincipal(principal)
	if err != nil {
		return nil, errors.New("no device identity")
	}
	rep := &cloudpbv2.LteModemReport{
		OrganizationId: id.TenantUUID, Device: principal, IntentId: basis.IntentID, IntentRevision: basis.Revision,
		Sequence: basis.Sequence, State: lteWireState[st.ModemState], ModemGeneration: st.ModemGen,
		ObservedAt: timestamppb.New(r.now()),
	}
	if st.Modem != nil {
		inv := &cloudpbv2.LteModemInventory{}
		if i := st.Inventory; i != nil {
			inv = &cloudpbv2.LteModemInventory{Serial: i.Serial, Manufacturer: i.Manufacturer, Model: i.Model, FirmwareRevision: i.FirmwareRevision}
		}
		rep.Inventory = inv
	}
	if len(st.WrittenSecret) != 0 {
		rep.RotatedSecret = &cloudpbv2.WrapScope{}
		if err := proto.Unmarshal(st.WrittenSecret, rep.RotatedSecret); err != nil {
			return nil, err
		}
		rep.CredentialModemGeneration = st.WrittenModemGen
	}

	return proto.MarshalOptions{Deterministic: true}.Marshal(rep)
}
