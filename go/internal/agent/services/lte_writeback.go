package services

import (
	"bytes"
	"context"
	"errors"
	"math"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func (r *LTEReporter) writeSecret(ctx context.Context, s *LTEStore, session *lteReportSession) error {
	st := s.State()
	defer st.clear()
	if st.Grant == nil || len(st.Rotated) == 0 || !st.WriteNeeded {
		return nil
	}
	principal := s.Principal()
	id, err := certs.ParseDevicePrincipal(principal)
	if err != nil {
		return err
	}
	if err := r.connect(s, session); err != nil {
		return err
	}
	target := &cloudpbv2.DeviceSecretWriteTarget{
		OrganizationId: id.TenantUUID, Device: principal, AppId: st.Grant.GetAppId(), Name: st.Grant.GetName(),
		GrantId: st.IntentID, GrantRevision: st.Revision,
	}
	client := cloudpbv2.NewDeviceSecretServiceClient(session.conn)
	sameWrite := func(current *LTEState, payload []byte) bool {
		return current.IntentID == st.IntentID && current.Revision == st.Revision &&
			current.RotatedModemGen == st.RotatedModemGen && current.LastFinished == st.LastFinished &&
			bytes.Equal(current.Rotated, st.Rotated) && bytes.Equal(current.WritePayload, payload)
	}
	queued := func(payload []byte) func() bool {
		return func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return sameWrite(&s.state, payload)
		}
	}
	update := func(f func(*LTEState)) error {
		return s.update(func(current *LTEState) error {
			if !sameWrite(current, st.WritePayload) {
				return ErrLTEPrecondition
			}
			f(current)
			return nil
		})
	}
	var request *cloudpbv2.SetDeviceSecretRequest
	payload := st.WritePayload
	if len(payload) == 0 {
		lookupCtx, cancel := lteSendContext(ctx, s, queued(nil))
		state, err := client.GetWriteState(lookupCtx, target)
		cancel()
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
	stillQueued := queued(payload)
	ctx, cancel := lteSendContext(ctx, s, stillQueued)
	defer cancel()
	signed, err := session.signer.SignPayload(cloudpbv2.DeviceSecretService_SetSecret_FullMethodName, registrycrypto.DeviceSecretPayloadType, payload, uuid.NewString())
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
