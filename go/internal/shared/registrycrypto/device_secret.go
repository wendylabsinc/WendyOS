package registrycrypto

import (
	"bytes"
	"crypto/x509"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/protobuf/proto"
)

const DeviceSecretPayloadType = "wendycloud.v2.SetDeviceSecretRequest"

func SealDeviceSecret(target *cloudpbv2.DeviceSecretWriteTarget, version int32, value []byte, readers []*cloudpbv2.LteReader) (*cloudpbv2.SetDeviceSecretRequest, error) {
	session := SecretSession{OrganizationID: target.GetOrganizationId(), Audience: BrokerAudience}
	ref := SecretRef{AppID: target.GetAppId(), Name: target.GetName(), Version: version}
	if err := session.check(); err != nil {
		return nil, err
	}
	if err := ref.check(); err != nil {
		return nil, err
	}
	if !validSecretValue(value) || len(readers) == 0 || len(readers) > MaxLTEReaders {
		return nil, errors.New("invalid device secret value or reader count")
	}
	key := NewKey()
	defer clear(key)
	sealed, err := session.seal(ref, key, value)
	if err != nil {
		return nil, err
	}
	req := &cloudpbv2.SetDeviceSecretRequest{Target: target, Value: sealed}
	for _, reader := range readers {
		if KeyID(reader.GetPublicKey()) != reader.GetRecipientKeyId() {
			return nil, errors.New("device secret reader key id does not match")
		}
		wrapped, err := session.wrap(ref, key, reader.GetPrincipal(), reader.GetPublicKey())
		if err != nil {
			return nil, err
		}
		req.Wraps = append(req.Wraps, wrapped)
	}
	return req, nil
}

func DeviceSecretScope(v *cloudpbv2.SealedSecret) *cloudpbv2.WrapScope {
	ref := SecretRef{AppID: v.GetAppId(), Name: v.GetName(), Version: v.GetVersion()}
	return &cloudpbv2.WrapScope{Scope: &cloudpbv2.WrapScope_SecretVersion{SecretVersion: ref.scopeID()}, KeyId: v.GetSecretKeyId()}
}

func (s SecretSession) verifyDeviceSet(v *cloudpbv2.SignedSecretVersion, ref SecretRef, device, resource string) (*VerifiedSecret, *cloudpbv2.SealedSecret, error) {
	bad := errors.New("invalid device secret writer or authorization")
	id, err := certs.ParseDevicePrincipal(device)
	if err != nil || id.TenantUUID != s.OrganizationID || resource != device {
		return nil, nil, bad
	}
	op := strings.TrimPrefix(cloudpbv2.DeviceSecretService_SetSecret_FullMethodName, "/")
	setter := &VerifiedSecret{SetBy: device}
	payload, err := s.verifySecretStatement(v.GetSetRequest(), v.GetChainDer(), device, DeviceSecretPayloadType, op, &setter.SignedAt)
	if err != nil {
		return nil, nil, err
	}
	var req cloudpbv2.SetDeviceSecretRequest
	if err := decodeSecretStatement(payload, &req); err != nil {
		return nil, nil, err
	}
	target, value := req.GetTarget(), req.GetValue()
	if target.GetDevice() != device || target.GetOrganizationId() != s.OrganizationID ||
		target.GetAppId() != ref.AppID || target.GetName() != ref.Name ||
		value.GetAppId() != ref.AppID || value.GetName() != ref.Name || value.GetVersion() != ref.Version ||
		target.GetGrantId() == "" || target.GetGrantRevision() < 1 ||
		len(target.ProtoReflect().GetUnknown()) != 0 || len(value.ProtoReflect().GetUnknown()) != 0 {
		return nil, nil, bad
	}
	grant := v.GetWriterAuthorization()
	operator, grantResource, err := setterOf(grant, s.Audience)
	identity, parseErr := certs.ParsePrincipal(operator)
	if err != nil || parseErr != nil || identity.EntityType != certs.EntityUser ||
		grantResource != LTEResource(s.OrganizationID, id.EntityID, target.GetGrantId()) {
		return nil, nil, bad
	}
	op = strings.TrimPrefix(cloudpbv2.LteModemService_SetLteIntent_FullMethodName, "/")
	payload, err = s.verifySecretStatement(grant, v.GetWriterAuthorizationChainDer(), operator, "wendycloud.v2.LteModemIntent", op, nil)
	if err != nil {
		return nil, nil, err
	}
	var intent cloudpbv2.LteModemIntent
	if err := decodeSecretStatement(payload, &intent); err != nil {
		return nil, nil, err
	}
	if intent.GetOrganizationId() != s.OrganizationID || intent.GetDevice() != device ||
		intent.GetIntentId() != target.GetGrantId() || intent.GetRevision() != target.GetGrantRevision() ||
		intent.GetSecretWrite().GetAppId() != ref.AppID || intent.GetSecretWrite().GetName() != ref.Name ||
		intent.GetFactoryPassword() != nil || intent.GetFactoryWrap() != nil {
		return nil, nil, bad
	}
	scope := DeviceSecretScope(value)
	if len(req.GetWraps()) != len(intent.GetReaders()) || len(req.GetWraps()) == 0 {
		return nil, nil, bad
	}
	readers := make(map[string]string, len(intent.GetReaders()))
	for _, reader := range intent.GetReaders() {
		if KeyID(reader.GetPublicKey()) != reader.GetRecipientKeyId() {
			return nil, nil, bad
		}
		readers[reader.GetRecipientKeyId()] = reader.GetPrincipal()
	}
	for _, wrap := range req.GetWraps() {
		principal, ok := readers[wrap.GetRecipientKeyId()]
		if !ok || wrap.GetRecipient() != principal || wrap.GetRecipientKind() != cloudpbv2.RecipientKind_RECIPIENT_KIND_USER ||
			wrap.GetSuite() != cloudpbv2.KemSuite_KEM_SUITE_MLKEM768_X25519 || !proto.Equal(wrap.GetScope(), scope) {
			return nil, nil, bad
		}
		delete(readers, wrap.GetRecipientKeyId())
	}
	setter.KeyID = value.GetSecretKeyId()
	setter.grantID = target.GetGrantId()
	return setter, value, nil
}

func decodeSecretStatement(payload []byte, dst proto.Message) error {
	if err := proto.Unmarshal(payload, dst); err != nil {
		return errors.New("malformed secret statement")
	}
	canonical, err := (proto.MarshalOptions{Deterministic: true}).Marshal(dst)
	if err != nil || !bytes.Equal(canonical, payload) || len(dst.ProtoReflect().GetUnknown()) != 0 {
		return errors.New("noncanonical secret statement")
	}
	return nil
}

// LTERecoveryLookup requests only this session's wrap for the retained copy.
func (s SecretSession) LTERecoveryLookup(resp *cloudpbv2.GetLteModemResponse, device string) (*cloudpbv2.GetMyWrapsRequest, error) {
	id, err := certs.ParseDevicePrincipal(device)
	if err != nil || id.TenantUUID != s.OrganizationID || s.Key == nil {
		return nil, errors.New("invalid device or session for LTE recovery")
	}
	scope := resp.GetRecoverySecret()
	if scope.GetSecretVersion() == "" || scope.GetKeyId() == "" {
		return nil, refuse(CodeNoWrap, "No LTE recovery secret is available to this session")
	}
	return &cloudpbv2.GetMyWrapsRequest{
		OrganizationId: s.OrganizationID, LteRecoveryDevice: device, Scope: proto.CloneOf(scope),
		RecipientKeyId: KeyID(s.Key.PublicKey().Bytes()),
	}, nil
}

// openDeviceSecret opens the exact signed device version named by scope.
func (s SecretSession) openDeviceSecret(resp *cloudpbv2.GetMyWrapsResponse, scope *cloudpbv2.WrapScope, device string) ([]byte, string, error) {
	path := scope.GetSecretVersion()
	versionStart := strings.LastIndexByte(path, '/')
	if versionStart < 0 {
		return nil, "", errors.New("invalid recovery secret scope")
	}
	nameStart := strings.LastIndexByte(path[:versionStart], '/')
	version, err := strconv.ParseInt(path[versionStart+1:], 10, 32)
	if nameStart < 1 || err != nil {
		return nil, "", errors.New("invalid recovery secret scope")
	}
	ref := SecretRef{AppID: path[:nameStart], Name: path[nameStart+1 : versionStart], Version: int32(version)}
	if ref.scopeID() != path {
		return nil, "", errors.New("noncanonical recovery secret scope")
	}
	v, key, err := s.open(resp, ref)
	if err != nil {
		return nil, "", err
	}
	defer clear(key)
	if v.SetBy != device || v.KeyID != scope.GetKeyId() {
		return nil, "", ref.invalid("recovery version is for another device or key")
	}
	password, err := s.unseal(v.Sealed, ref, key)
	return password, v.grantID, err
}

func (s SecretSession) verifySecretStatement(req *cloudpbv2.SignedRequest, chain [][]byte, principal, payloadType, operation string, signedAt *time.Time) ([]byte, error) {
	return anchored(s.Anchors, func(anchor *x509.Certificate) ([]byte, error) {
		payload, at, err := verifySignedFor(s.Audience, req, chain, anchor, principal, s.OrganizationID, payloadType, operation, time.Now())
		if signedAt != nil {
			*signedAt = at
		}
		return payload, err
	})
}
