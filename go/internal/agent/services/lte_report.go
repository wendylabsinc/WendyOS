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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wendylabsinc/wendy/go/internal/agent/devicesign"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// LTEReporter makes and sends the device's LTE reports (WDY-4690): one
// LteModemReport per reportable change of the store, its credential sealed
// to the applied revision's readers and kept, unsigned, in the sealed store;
// signed afresh (nonce, iat, expiry) at every send. Offline it keeps the
// newest unsent report; nothing is lost while it waits.
type LTEReporter struct {
	logger *zap.Logger
	lte    *LTE
	retry  time.Duration
	now    func() time.Time
	dial   func(cloudURL, certPEM, keyPEM, chainPEM string) (cloudpbv2.DeviceLteServiceClient, io.Closer, error)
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
		dial: func(cloudURL, certPEM, keyPEM, chainPEM string) (cloudpbv2.DeviceLteServiceClient, io.Closer, error) {
			conn, closer, err := dialDeviceCloud(cloudURL, certPEM, keyPEM, chainPEM)
			if err != nil {
				return nil, nil, err
			}
			return cloudpbv2.NewDeviceLteServiceClient(conn), closer, nil
		},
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
			if err := r.step(ctx, s); err != nil && ctx.Err() == nil {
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

// step queues the owed report, then sends the queued one.
func (r *LTEReporter) step(ctx context.Context, s *LTEStore) error {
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
	signed, err := signer.SignPayload(cloudpbv2.DeviceLteService_ReportLteModem_FullMethodName, "wendycloud.v2.LteModemReport", payload, uuid.NewString())
	if err != nil {
		return err
	}
	client, closer, err := r.dial(cloudURL, certPEM, keyPEM, chainPEM)
	if err != nil {
		return err
	}
	defer func() { _ = closer.Close() }()
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// Sent only while this report is still the store's queued one: a removal,
	// a newer revision or the enrollment's end while dialing or waiting
	// cancels it.
	stillQueued := func() bool {
		i, q, p := s.QueuedReport()
		return r.lte.Store() == s && i == intentID && q == seq && bytes.Equal(p, payload)
	}
	go func() {
		for {
			changed := s.Changed()
			if !stillQueued() {
				cancel()
				return
			}
			select {
			case <-callCtx.Done():
				return
			case <-changed:
			}
		}
	}()
	if !stillQueued() {
		return nil
	}
	_, err = client.ReportLteModem(callCtx, signed)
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

// build makes the unsigned report payload of basis: the last confirmed
// rotated password, if any, sealed under a fresh key wrapped to each reader
// of the applied revision. Never the factory or pending password.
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
	if st.Rotated != nil {
		var readers cloudpbv2.LteModemIntent
		if err := proto.Unmarshal(st.Readers, &readers); err != nil {
			return nil, err
		}
		key := registrycrypto.NewKey()
		defer clear(key)
		keyID := registrycrypto.KeyID(key)
		nonce, ct, err := registrycrypto.LTESeal{OrganizationID: id.TenantUUID, Device: principal, IntentID: basis.IntentID, Counter: basis.Sequence, KeyID: keyID}.
			SealCredential(key, st.Rotated)
		if err != nil {
			return nil, err
		}
		rep.Credential = &cloudpbv2.LteSealedPassword{KeyId: keyID, Nonce: nonce, Ciphertext: ct}
		rep.CredentialModemGeneration = st.RotatedModemGen
		scope := registrycrypto.LTEScopeID(id.EntityID, basis.IntentID, basis.Sequence)
		for _, reader := range readers.GetReaders() {
			enc, wct, err := registrycrypto.Wrap{
				OrganizationID: id.TenantUUID, Scope: registrycrypto.ScopeLTECredential, ScopeID: scope, KeyID: keyID,
				RecipientKind: registrycrypto.RecipientUser, Recipient: reader.GetPrincipal(), RecipientKeyID: reader.GetRecipientKeyId(),
			}.Seal(reader.GetPublicKey(), key)
			if err != nil {
				return nil, fmt.Errorf("wrapping to reader %s: %w", reader.GetRecipientKeyId(), err)
			}
			rep.CredentialWraps = append(rep.CredentialWraps, &cloudpbv2.KeyWrap{
				Suite: cloudpbv2.KemSuite_KEM_SUITE_MLKEM768_X25519, RecipientKind: cloudpbv2.RecipientKind_RECIPIENT_KIND_USER,
				Recipient: reader.GetPrincipal(), RecipientKeyId: reader.GetRecipientKeyId(),
				Scope: &cloudpbv2.WrapScope{Scope: &cloudpbv2.WrapScope_LteCredential{LteCredential: scope}, KeyId: keyID},
				Enc:   enc, Ciphertext: wct,
			})
		}
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(rep)
}
