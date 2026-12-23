package services

import (
	"bytes"
	"context"
	"errors"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/agent/devicesign"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func (r *LTEReporter) writeSecret(ctx context.Context, s *LTEStore) error {
	st := s.State()
	defer st.clear()
	if st.Grant == nil || len(st.Rotated) == 0 || !st.WriteNeeded {
		return nil
	}
	r.mu.Lock()
	cloudURL, certPEM, keyPEM, chainPEM := r.cloudURL, r.certPEM, r.keyPEM, r.chainPEM
	r.mu.Unlock()
	principal := s.Principal()
	if lteCertPrincipal(certPEM) != principal {
		return errors.New("no device identity for the store's enrollment")
	}
	id, err := certs.ParseDevicePrincipal(principal)
	if err != nil {
		return err
	}
	signer, err := devicesign.New(certPEM, keyPEM)
	if err != nil {
		return err
	}
	target := &cloudpbv2.DeviceSecretWriteTarget{
		OrganizationId: id.TenantUUID, Device: principal, AppId: st.Grant.GetAppId(), Name: st.Grant.GetName(),
		GrantId: st.IntentID, GrantRevision: st.Revision,
	}
	client, closer, err := r.dialSecret(cloudURL, certPEM, keyPEM, chainPEM)
	if err != nil {
		return err
	}
	defer func() { _ = closer.Close() }()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	update := func(f func(*LTEState)) error {
		return s.update(func(current *LTEState) error {
			if current.IntentID != st.IntentID || current.Revision != st.Revision ||
				current.RotatedModemGen != st.RotatedModemGen || current.LastFinished != st.LastFinished || !bytes.Equal(current.Rotated, st.Rotated) ||
				!bytes.Equal(current.WritePayload, st.WritePayload) {
				return ErrLTEPrecondition
			}
			f(current)
			return nil
		})
	}
	var request *cloudpbv2.SetDeviceSecretRequest
	payload := st.WritePayload
	if len(payload) == 0 {
		state, err := client.GetWriteState(ctx, target)
		if err != nil {
			return err
		}
		version := state.GetCurrentVersion()
		if version < 0 || version == math.MaxInt32 {
			return errors.New("invalid current device secret version")
		}
		var readers cloudpbv2.LteModemIntent
		if err := proto.Unmarshal(st.Readers, &readers); err != nil {
			return err
		}
		request, err = registrycrypto.SealDeviceSecret(target, version+1, st.Rotated, readers.GetReaders())
		if err != nil {
			return err
		}
		payload, err = (proto.MarshalOptions{Deterministic: true}).Marshal(request)
		if err != nil {
			return err
		}
		if err := update(func(current *LTEState) { current.WritePayload = bytes.Clone(payload) }); err != nil {
			return err
		}
		st.WritePayload = payload
	} else {
		request = &cloudpbv2.SetDeviceSecretRequest{}
		if err := proto.Unmarshal(payload, request); err != nil || !proto.Equal(request.GetTarget(), target) {
			return errors.New("invalid queued device secret write")
		}
	}
	stillQueued := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.state.IntentID == st.IntentID && s.state.Revision == st.Revision &&
			bytes.Equal(s.state.WritePayload, payload)
	}
	go func() {
		for {
			changed := s.Changed()
			if !stillQueued() {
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
	signed, err := signer.SignPayload(cloudpbv2.DeviceSecretService_SetSecret_FullMethodName, registrycrypto.DeviceSecretPayloadType, payload, uuid.NewString())
	if err != nil {
		return err
	}
	if !stillQueued() {
		return nil
	}
	response, err := client.SetSecret(ctx, signed)
	value := request.GetValue()
	if status.Code(err) == codes.Aborted && stillQueued() {
		state, stateErr := client.GetWriteState(ctx, target)
		if stateErr == nil && state.GetCurrentVersion() >= value.GetVersion() {
			return errors.Join(err, update(func(current *LTEState) { current.WritePayload = nil }))
		}
		if r.pull != nil {
			r.pull()
		}
	}
	if err != nil {
		return err
	}
	info := response.GetSecret()
	if info.GetAppId() != target.GetAppId() || info.GetName() != target.GetName() ||
		info.GetVersion() != value.GetVersion() || info.GetSecretKeyId() != value.GetSecretKeyId() {
		return errors.New("device secret acknowledgment does not match the queued write")
	}
	scope, err := proto.Marshal(registrycrypto.DeviceSecretScope(value))
	if err != nil {
		return err
	}
	return update(func(current *LTEState) {
		current.WritePayload, current.WrittenSecret, current.WriteNeeded = nil, scope, false
		current.WrittenModemGen = st.RotatedModemGen
		current.changed()
	})
}
