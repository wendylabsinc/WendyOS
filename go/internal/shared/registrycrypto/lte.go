package registrycrypto

import (
	"crypto/hpke"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/protobuf/proto"

	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"
)

// LTE modem passwords (WDY-4690, service-protos wendycloud/v2/lte.proto;
// layouts and vectors: conformance/lte). A password is sealed under a fresh
// 32-byte key, and the key reaches its recipients as a Wrap at
// ScopeLTEFactory (to the device) or ScopeLTECredential (to readers).

// RecipientKind values a wrap names.
const (
	RecipientDevice byte = 1
	RecipientUser   byte = 2
)

const (
	lteFactoryLabel    = "wendy-lte-factory-v1"
	lteCredentialLabel = "wendy-lte-credential-v1"
	// MaxLTEPassword is the longest password a seal accepts, in bytes.
	MaxLTEPassword = 256
)

// LTEScopeID is the wrap scope id "<device_uuid>/<intent_id>/<counter>":
// counter is the intent revision at ScopeLTEFactory, the report sequence at
// ScopeLTECredential.
func LTEScopeID(deviceUUID, intentID string, counter uint64) string {
	return deviceUUID + "/" + intentID + "/" + strconv.FormatUint(counter, 10)
}

// LTESeal binds one LteSealedPassword. Counter is the intent revision for a
// factory seal, the report sequence for a credential seal; KeyID is the
// sealing key's id (LteSealedPassword.key_id).
type LTESeal struct {
	OrganizationID string `json:"organizationId"`
	Device         string `json:"device"` // SPIFFE URI
	IntentID       string `json:"intentId"`
	Counter        uint64 `json:"counter"`
	KeyID          string `json:"keyId"`
}

// aad = label ‖ lp(org) ‖ lp(device) ‖ lp(intent_id) ‖ lp(decimal counter) ‖ lp(key_id).
func (s LTESeal) aad(label string) ([]byte, error) {
	return appendAll([]byte(label), s.OrganizationID, s.Device, s.IntentID, strconv.FormatUint(s.Counter, 10), s.KeyID)
}

// ValidLTEPassword reports whether p is 1..256 bytes of UTF-8 without NUL.
func ValidLTEPassword(p []byte) bool {
	return len(p) > 0 && len(p) <= MaxLTEPassword && utf8.Valid(p) && !strings.ContainsRune(string(p), 0)
}

func (s LTESeal) seal(label string, key, password []byte) (nonce, ciphertext []byte, err error) {
	if !ValidLTEPassword(password) {
		return nil, nil, errors.New("LTE password must be 1..256 bytes of UTF-8 without NUL")
	}
	gcm, aad, err := s.gcm(label, key)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, nonceSize)
	rand.Read(nonce)
	return nonce, gcm.Seal(nil, nonce, password, aad), nil
}

func (s LTESeal) open(label string, key, nonce, ciphertext []byte) ([]byte, error) {
	gcm, aad, err := s.gcm(label, key)
	if err != nil {
		return nil, err
	}
	if len(nonce) != nonceSize {
		return nil, ErrOpen
	}
	password, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil || !ValidLTEPassword(password) {
		return nil, ErrOpen
	}
	return password, nil
}

func (s LTESeal) gcm(label string, key []byte) (cipher.AEAD, []byte, error) {
	if len(key) != KeySize || KeyID(key) != s.KeyID {
		return nil, nil, errors.New("LTE seal key does not match key_id")
	}
	aad, err := s.aad(label)
	if err != nil {
		return nil, nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	return gcm, aad, err
}

// SealFactory seals an intent's factory password; it returns
// LteSealedPassword.nonce and .ciphertext.
func (s LTESeal) SealFactory(key, password []byte) (nonce, ciphertext []byte, err error) {
	return s.seal(lteFactoryLabel, key, password)
}

// OpenFactory opens an intent's factory password.
func (s LTESeal) OpenFactory(key, nonce, ciphertext []byte) ([]byte, error) {
	return s.open(lteFactoryLabel, key, nonce, ciphertext)
}

// SealCredential seals a report's last confirmed rotated password.
func (s LTESeal) SealCredential(key, password []byte) (nonce, ciphertext []byte, err error) {
	return s.seal(lteCredentialLabel, key, password)
}

// OpenCredential opens a report's credential.
func (s LTESeal) OpenCredential(key, nonce, ciphertext []byte) ([]byte, error) {
	return s.open(lteCredentialLabel, key, nonce, ciphertext)
}

const (
	lteReportPayloadType = "wendycloud.v2.LteModemReport"
	lteReportOperation   = "wendycloud.v2.DeviceLteService/ReportLteModem"
)

// SealLTEFactory seals an intent's factory password under a fresh key and
// wraps that key to the device's verified registration (ScopeLTEFactory).
// deviceUUID is the UUID in device's SPIFFE URI.
func SealLTEFactory(organizationID, device, deviceUUID, intentID string, revision int32, devicePublicKey, password []byte) (*cloudpbv2.LteSealedPassword, *cloudpbv2.KeyWrap, error) {
	if revision < 1 {
		return nil, nil, errors.New("intent revision must be 1 or more")
	}
	key := NewKey()
	defer clear(key)
	s := LTESeal{OrganizationID: organizationID, Device: device, IntentID: intentID, Counter: uint64(revision), KeyID: KeyID(key)}
	nonce, ciphertext, err := s.SealFactory(key, password)
	if err != nil {
		return nil, nil, err
	}
	w := Wrap{OrganizationID: organizationID, Scope: ScopeLTEFactory, ScopeID: LTEScopeID(deviceUUID, intentID, uint64(revision)), KeyID: s.KeyID, RecipientKind: RecipientDevice, Recipient: device, RecipientKeyID: KeyID(devicePublicKey)}
	enc, wrapped, err := w.Seal(devicePublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	return &cloudpbv2.LteSealedPassword{KeyId: s.KeyID, Nonce: nonce, Ciphertext: ciphertext},
		&cloudpbv2.KeyWrap{
			Scope:         &cloudpbv2.WrapScope{Scope: &cloudpbv2.WrapScope_LteFactory{LteFactory: w.ScopeID}, KeyId: w.KeyID},
			RecipientKind: cloudpbv2.RecipientKind(w.RecipientKind), Recipient: device, RecipientKeyId: w.RecipientKeyID,
			Suite: cloudpbv2.KemSuite_KEM_SUITE_MLKEM768_X25519, Enc: enc, Ciphertext: wrapped,
		}, nil
}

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
// identity and tenant, then monotonicity against kept (the entry for the
// report's intent_id, or the zero value). It returns the report and what to
// keep. A response without a report returns (nil, kept, nil).
func VerifyLTEReport(resp *cloudpbv2.GetLteModemResponse, anchors []*x509.Certificate, device, organizationID string, kept LTEKept) (*cloudpbv2.LteModemReport, LTEKept, error) {
	if resp.GetReport() == nil {
		return nil, kept, nil
	}
	id, err := certs.ParseDevicePrincipal(device)
	if err != nil || id.TenantUUID != organizationID {
		return nil, kept, errors.New("device is not a device of the organization")
	}
	payload, err := anchored(anchors, func(a *x509.Certificate) ([]byte, error) {
		p, _, err := verifySigned(resp.GetReport(), resp.GetChainDer(), a, device, organizationID, lteReportPayloadType, lteReportOperation, time.Now())
		return p, err
	})
	if err != nil {
		return nil, kept, fmt.Errorf("LTE report does not verify: %w", err)
	}
	var report cloudpbv2.LteModemReport
	if err := proto.Unmarshal(payload, &report); err != nil {
		return nil, kept, errors.New("LTE report is malformed")
	}
	if report.GetDevice() != device || report.GetOrganizationId() != organizationID {
		return nil, kept, errors.New("LTE report is for another device")
	}
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	if kept.IntentID == report.GetIntentId() {
		if report.GetSequence() < kept.Sequence {
			return nil, kept, errors.New("LTE report is older than one already shown")
		}
		if report.GetSequence() == kept.Sequence && digest != kept.PayloadSHA256 {
			return nil, kept, errors.New("LTE report differs from the one already shown at its sequence")
		}
	}
	// Cloud's copy of the inventory must be the signed one.
	if resp.GetInventory() != nil && report.GetInventory() != nil && !proto.Equal(resp.GetInventory(), report.GetInventory()) {
		return nil, kept, errors.New("LTE inventory differs from the signed report")
	}
	return &report, LTEKept{IntentID: report.GetIntentId(), Sequence: report.GetSequence(), PayloadSHA256: digest}, nil
}

// OpenLTECredential opens a verified report's credential with this reader's
// key: its wrap (ScopeLTECredential, to recipient) and the credential seal.
// It returns nil when the report has no credential.
func OpenLTECredential(report *cloudpbv2.LteModemReport, priv hpke.PrivateKey, recipient string) ([]byte, error) {
	c := report.GetCredential()
	if c == nil {
		return nil, nil
	}
	id, err := certs.ParseDevicePrincipal(report.GetDevice())
	if err != nil {
		return nil, err
	}
	pub := priv.PublicKey().Bytes()
	keyID := KeyID(pub)
	for _, kw := range report.GetCredentialWraps() {
		if kw.GetRecipientKeyId() != keyID {
			continue
		}
		w := Wrap{OrganizationID: report.GetOrganizationId(), Scope: ScopeLTECredential, ScopeID: LTEScopeID(id.EntityID, report.GetIntentId(), report.GetSequence()), KeyID: c.GetKeyId(), RecipientKind: RecipientUser, Recipient: recipient, RecipientKeyID: keyID}
		key, err := w.Open(priv, kw.GetEnc(), kw.GetCiphertext())
		if err != nil {
			return nil, err
		}
		defer clear(key)
		s := LTESeal{OrganizationID: report.GetOrganizationId(), Device: report.GetDevice(), IntentID: report.GetIntentId(), Counter: report.GetSequence(), KeyID: c.GetKeyId()}
		return s.OpenCredential(key, c.GetNonce(), c.GetCiphertext())
	}
	return nil, errors.New("the LTE report has no wrap for this browser's key")
}
