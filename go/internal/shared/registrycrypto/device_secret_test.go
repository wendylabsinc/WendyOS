package registrycrypto

import (
	"strings"
	"testing"

	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/protobuf/proto"
)

func TestDeviceSecretRecoveryVerifiesTheHistoricalGrant(t *testing.T) {
	p := newTestPKI(t)
	const deviceID = "7c1d3e5f-2a4b-4c6d-8e9f-0a1b2c3d4e5f"
	const grantID = "0f8b6c1e-4d2a-4e7b-9c3f-1a2b3c4d5e6f"
	device := "spiffe://wendy.sh/tenant/" + p.tenant + "/device/" + deviceID
	operator := "spiffe://wendy.sh/tenant/" + p.tenant + "/operator/alice"
	reader, _ := p.session(t, operator)
	readers := []*cloudpbv2.LteReader{{Principal: operator, RecipientKeyId: reader.keyID, PublicKey: reader.kem.PublicKey().Bytes()}}
	target := &cloudpbv2.DeviceSecretWriteTarget{
		OrganizationId: p.tenant, Device: device, AppId: "wendy-lte-service", Name: "LTE_ROTATED_PASSWORD", GrantId: grantID, GrantRevision: 2,
	}
	intent := &cloudpbv2.LteModemIntent{
		OrganizationId: p.tenant, Device: device, IntentId: grantID, Revision: 2, Readers: readers,
		SecretWrite: &cloudpbv2.DeviceSecretWriteGrant{AppId: target.GetAppId(), Name: target.GetName()},
	}
	req, err := SealDeviceSecret(target, 3, []byte("synthetic rotated value"), readers)
	if err != nil {
		t.Fatal(err)
	}
	scope := DeviceSecretScope(req.GetValue())
	signed := p.sign(t, device, strings.TrimPrefix(cloudpbv2.DeviceSecretService_SetSecret_FullMethodName, "/"), req)
	authorize := func(intent *cloudpbv2.LteModemIntent) *cloudpbv2.SignedRequest {
		raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(intent)
		if err != nil {
			t.Fatal(err)
		}
		sig := p.signSecret(t, operator, raw, func(c *registrationClaims) {
			c.Operation = strings.TrimPrefix(cloudpbv2.LteModemService_SetLteIntent_FullMethodName, "/")
			c.Target.Resource = LTEResource(p.tenant, deviceID, grantID)
		}).GetSetRequest()
		sig.PayloadType = "wendycloud.v2.LteModemIntent"
		return sig
	}
	version := &cloudpbv2.SignedSecretVersion{
		SetRequest: signed, ChainDer: p.chain, WriterAuthorization: authorize(intent), WriterAuthorizationChainDer: p.chain,
	}
	resp := &cloudpbv2.GetMyWrapsResponse{Wraps: req.GetWraps(), SecretVersions: []*cloudpbv2.SignedSecretVersion{version}}
	s := SecretSession{OrganizationID: p.tenant, Principal: operator, Audience: BrokerAudience, Anchors: p.anchors, Key: reader.kem}
	lookup, err := s.LTERecoveryLookup(&cloudpbv2.GetLteModemResponse{RecoverySecret: scope}, device)
	if err != nil || lookup.GetLteRecoveryDevice() != device || lookup.GetRecipientKeyId() != reader.keyID ||
		!proto.Equal(lookup.GetScope(), scope) {
		t.Fatalf("recovery lookup did not bind the exact retained scope and reader: %v", err)
	}
	got, err := s.OpenDeviceSecret(resp, lookup.GetScope(), device)
	if err != nil || string(got) != "synthetic rotated value" {
		t.Fatalf("recovery failed: %v", err)
	}
	if _, err := s.OpenDeviceSecret(resp, scope, strings.Replace(device, "7c1d", "7c1e", 1)); err == nil {
		t.Fatal("opened another device's recovery secret")
	}
	intent.SecretWrite.Name = "ANOTHER_SECRET"
	version.WriterAuthorization = authorize(intent)
	if _, err := s.OpenDeviceSecret(resp, scope, device); err == nil {
		t.Fatal("accepted a grant for another name")
	}
	version.WriterAuthorization = nil
	if _, err := s.OpenDeviceSecret(resp, scope, device); err == nil {
		t.Fatal("accepted an unproven device setter")
	}
}
