package registrycrypto

import (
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
