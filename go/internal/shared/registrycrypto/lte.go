package registrycrypto

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/protobuf/proto"

	"errors"
	"unicode/utf8"
)

// RecipientKind values a wrap names.
const (
	RecipientDevice byte = 1
	RecipientUser   byte = 2
	MaxLTEPassword       = 256
)

func ValidLTEPassword(p []byte) bool {
	return len(p) > 0 && len(p) <= MaxLTEPassword && utf8.Valid(p) && bytes.IndexByte(p, 0) < 0
}

const (
	lteReportPayloadType = "wendycloud.v2.LteModemReport"
	lteReportOperation   = "wendycloud.v2.DeviceLteService/ReportLteModem"
)

// LTEKept is what a reader keeps per (device, intent_id) from the last report
// it accepted, to refuse a replayed older one.
type LTEKept struct {
	IntentID      string `json:"intentId"`
	Sequence      uint64 `json:"sequence,string"`
	PayloadSHA256 string `json:"payloadSha256"`
}

// VerifyLTEReport checks GetLteModemResponse.report as the client rule in
// lte.proto says, anchored to the operator's own CAs (SessionCAs): the
// device signature and chain at the signed iat, operation, payload type,
// identity and tenant, then monotonicity against kept (what the reader kept
// per intent_id for this device). It returns the report and the entry to keep
// for its intent_id. A nil signed report returns (nil, LTEKept{}, nil).
func VerifyLTEReport(signed *cloudpbv2.SignedRequest, resp *cloudpbv2.GetLteModemResponse, anchors []*x509.Certificate, device, organizationID string, kept map[string]LTEKept) (*cloudpbv2.LteModemReport, LTEKept, error) {
	var none LTEKept
	if signed == nil {
		return nil, none, nil
	}
	id, err := certs.ParseDevicePrincipal(device)
	if err != nil || id.TenantUUID != organizationID {
		return nil, none, errors.New("device is not a device of the organization")
	}
	payload, err := anchored(anchors, func(a *x509.Certificate) ([]byte, error) {
		p, _, err := verifySigned(signed, resp.GetChainDer(), a, device, organizationID, lteReportPayloadType, lteReportOperation, time.Now())
		return p, err
	})
	if err != nil {
		return nil, none, refuse(CodeReportInvalid, "LTE report does not verify: "+err.Error())
	}
	var report cloudpbv2.LteModemReport
	if err := proto.Unmarshal(payload, &report); err != nil {
		return nil, none, refuse(CodeReportInvalid, "LTE report is malformed")
	}
	if report.GetCredential() != nil || len(report.GetCredentialWraps()) != 0 {
		return nil, none, refuse(CodeReportInvalid, "LTE report contains a legacy credential")
	}
	if report.GetDevice() != device || report.GetOrganizationId() != organizationID {
		return nil, none, refuse(CodeReportInvalid, "LTE report is for another device")
	}
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	if k, ok := kept[report.GetIntentId()]; ok {
		if report.GetSequence() < k.Sequence {
			return nil, none, refuse(CodeReportStale, "LTE report is older than one already shown")
		}
		if report.GetSequence() == k.Sequence && digest != k.PayloadSHA256 {
			return nil, none, refuse(CodeReportStale, "LTE report differs from the one already shown at its sequence")
		}
	}
	// Cloud's copy of the inventory must be the signed one (of `report`).
	if signed == resp.GetReport() && resp.GetInventory() != nil && report.GetInventory() != nil && !proto.Equal(resp.GetInventory(), report.GetInventory()) {
		return nil, none, refuse(CodeReportInvalid, "LTE inventory differs from the signed report")
	}
	return &report, LTEKept{IntentID: report.GetIntentId(), Sequence: report.GetSequence(), PayloadSHA256: digest}, nil
}

// MaxLTEReaders bounds LteModemIntent.readers.
const MaxLTEReaders = 32

// LTEIntent is what an operator chose for one LteModemIntent revision.
type LTEIntent struct {
	Device        string // SPIFFE URI
	IntentID      string // lower-case UUID
	Revision      int32
	ReaderKeyIDs  []string
	FactorySecret *cloudpbv2.SecretRef
	SecretWrite   *cloudpbv2.DeviceSecretWriteGrant
	ReplaceModem  bool
	ValidUntil    time.Time
}

// BuildLTEIntent verifies resp (GetRecipientKeys for the device and the
// readers) against anchors and returns the LteModemIntent payload for the
// caller to sign, with the readers it lists. Every reader must verify as an
// approved session. The factory version is delivered by an app deployment.
func BuildLTEIntent(resp *cloudpbv2.GetRecipientKeysResponse, anchors []*x509.Certificate, organizationID string, in LTEIntent) ([]byte, []Recipient, error) {
	id, err := certs.ParseDevicePrincipal(in.Device)
	if err != nil || id.TenantUUID != organizationID {
		return nil, nil, errors.New("device is not a device of the organization")
	}
	if u, err := uuid.Parse(in.IntentID); err != nil || u.String() != in.IntentID {
		return nil, nil, errors.New("intent id must be a lower-case UUID")
	}
	switch {
	case in.Revision < 1:
		return nil, nil, errors.New("intent revision must be 1 or more")
	case in.Revision == 1 && in.FactorySecret == nil:
		return nil, nil, errors.New("the first revision needs a factory secret assignment")
	case in.Revision == 1 && in.ReplaceModem:
		return nil, nil, errors.New("a replacement needs an existing binding")
	case !in.ValidUntil.After(time.Now()):
		return nil, nil, errors.New("valid until must be in the future")
	case len(in.ReaderKeyIDs) < 1 || len(in.ReaderKeyIDs) > MaxLTEReaders:
		return nil, nil, fmt.Errorf("choose 1 to %d password readers", MaxLTEReaders)
	}
	grant := SecretRef{AppID: in.SecretWrite.GetAppId(), Name: in.SecretWrite.GetName(), Version: 1}
	if err := grant.check(); err != nil {
		return nil, nil, err
	}
	if in.FactorySecret != nil {
		factory := SecretRef{AppID: grant.AppID, Name: in.FactorySecret.GetName(), Version: in.FactorySecret.GetVersion()}
		if err := factory.check(); err != nil {
			return nil, nil, err
		}
		if factory.Name == grant.Name {
			return nil, nil, errors.New("factory and rotated secrets require distinct names")
		}
	}
	keys, conflicted := VerifyRecipients(resp, anchors, organizationID)
	byID := map[string]Recipient{}
	for _, k := range keys {
		if !k.Device {
			byID[k.KeyID] = k
		}
	}
	intent := &cloudpbv2.LteModemIntent{OrganizationId: organizationID, Device: in.Device, IntentId: in.IntentID, Revision: in.Revision, ValidUntil: timestamppb.New(in.ValidUntil), ReplaceModem: in.ReplaceModem, FactorySecret: in.FactorySecret, SecretWrite: in.SecretWrite}
	var readers []Recipient
	seen := map[string]bool{}
	for _, keyID := range in.ReaderKeyIDs {
		r, ok := byID[keyID]
		if seen[keyID] || !ok || r.Status(conflicted) != StatusApproved {
			return nil, nil, refuse(CodeReaderNotApproved, fmt.Sprintf("Reader key %.12s is not a verified approved session", keyID))
		}
		seen[keyID] = true
		readers = append(readers, r)
		intent.Readers = append(intent.Readers, &cloudpbv2.LteReader{Principal: r.Principal, RecipientKeyId: r.KeyID, PublicKey: r.PublicKey})
	}
	payload, err := proto.Marshal(intent)
	return payload, readers, err
}

// LTEResource is the signed target.resource of SetLteIntent and
// RemoveLteIntent: "org/<organization_id>/device/<device_uuid>/lte/<intent_id>".
func LTEResource(organizationID, deviceUUID, intentID string) string {
	return "org/" + organizationID + "/device/" + deviceUUID + "/lte/" + intentID
}

// LTEStatus is the same status shown by the native CLI and browser.
type LTEStatus struct {
	State                     string            `json:"state"`
	IntentID                  string            `json:"intentId,omitempty"`
	Revision                  int32             `json:"revision,omitempty"`
	ModemState                string            `json:"modemState,omitempty"`
	ObservedAt                string            `json:"observedAt,omitempty"`
	Inventory                 map[string]string `json:"inventory,omitempty"`
	ModemGeneration           uint32            `json:"modemGeneration,omitempty"`
	CredentialModemGeneration uint32            `json:"credentialModemGeneration,omitempty"`
	// Revocations come from Cloud, independently of the signed device report.
	RevokedReaderKeyIDs []string `json:"revokedReaderKeyIds,omitempty"`
	Verified            bool     `json:"verified"`
	report              *cloudpbv2.LteModemReport
}

func ReadLTEStatus(resp *cloudpbv2.GetLteModemResponse, anchors []*x509.Certificate, device, org string, kept map[string]LTEKept) (*LTEStatus, error) {
	out := &LTEStatus{
		State: resp.GetState().String(), IntentID: resp.GetIntentId(), Revision: resp.GetRevision(),
		ModemGeneration: resp.GetInventoryModemGeneration(), RevokedReaderKeyIDs: resp.GetRevokedReaderKeyIds(),
	}
	state, observed, inventory := resp.GetModemState(), resp.GetObservedAt(), resp.GetInventory()
	if resp.GetReport() == nil && (inventory != nil || observed != nil || state != cloudpbv2.LteModemState_LTE_MODEM_STATE_UNSPECIFIED) {
		return nil, refuse(CodeReportInvalid, "LTE status was served without its signed report")
	}
	report, entry, err := VerifyLTEReport(resp.GetReport(), resp, anchors, device, org, kept)
	if err != nil {
		return nil, err
	}
	if report != nil {
		if !proto.Equal(inventory, report.GetInventory()) || (out.ModemGeneration != 0 && out.ModemGeneration != report.GetModemGeneration()) {
			return nil, refuse(CodeReportInvalid, "LTE inventory differs from the signed report")
		}
		// Cloud withholds status while the signed inventory is from an earlier revision.
		if state != cloudpbv2.LteModemState_LTE_MODEM_STATE_UNSPECIFIED || observed != nil {
			if state != report.GetState() || !proto.Equal(observed, report.GetObservedAt()) ||
				(out.IntentID != "" && out.IntentID != report.GetIntentId()) ||
				(out.Revision != 0 && out.Revision != report.GetIntentRevision()) {
				return nil, refuse(CodeReportInvalid, "LTE status differs from the signed report")
			}
		}
		out.Verified = true
		out.report = report
		out.ModemGeneration = report.GetModemGeneration()
		out.CredentialModemGeneration = report.GetCredentialModemGeneration()
		if kept != nil {
			kept[entry.IntentID] = entry
		}
	}
	if state != cloudpbv2.LteModemState_LTE_MODEM_STATE_UNSPECIFIED {
		out.ModemState = state.String()
	}
	if observed != nil && observed.IsValid() {
		out.ObservedAt = observed.AsTime().UTC().Format(time.RFC3339)
	}
	if inventory != nil {
		out.Inventory = map[string]string{"serial": inventory.GetSerial(), "manufacturer": inventory.GetManufacturer(), "model": inventory.GetModel(), "firmwareRevision": inventory.GetFirmwareRevision()}
	}
	return out, nil
}

// LTERecovery describes the retained credential and the report that confirms it.
type LTERecovery struct {
	Password       []byte `json:"-"`
	PreviousModem  bool   `json:"previousModem"`
	EarlierBinding bool   `json:"earlierBinding"`
	ObservedAt     string `json:"observedAt,omitempty"`
}

func (s SecretSession) RecoverLTE(resp *cloudpbv2.GetLteModemResponse, wraps *cloudpbv2.GetMyWrapsResponse, device string, kept map[string]LTEKept) (*LTERecovery, error) {
	status, err := ReadLTEStatus(resp, s.Anchors, device, s.OrganizationID, kept)
	if err != nil {
		return nil, err
	}
	scope := resp.GetRecoverySecret()
	password, grantID, err := s.openDeviceSecret(wraps, scope, device)
	if err != nil {
		return nil, err
	}
	out := &LTERecovery{Password: password, EarlierBinding: grantID != resp.GetIntentId()}
	report := status.report
	if report != nil && proto.Equal(report.GetRotatedSecret(), scope) {
		out.PreviousModem = !out.EarlierBinding && report.GetCredentialModemGeneration() != report.GetModemGeneration()
		if observed := report.GetObservedAt(); observed != nil && observed.IsValid() {
			out.ObservedAt = observed.AsTime().UTC().Format(time.RFC3339)
		}
	}
	return out, nil
}
