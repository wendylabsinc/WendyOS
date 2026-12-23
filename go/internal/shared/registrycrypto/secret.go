package registrycrypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hpke"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// App secrets (WDY-4691, service-protos registry.proto SignedSecretVersion;
// seal layout: conformance/registry, secret seal). Cloud is an untrusted
// courier: a version is used only when its setter's signed SetSecret request
// verifies here. No error names a value or a key.

const (
	setSecretPayloadType = "wendycloud.v2.SetSecretRequest"
	setSecretOperation   = "wendycloud.v2.ArtifactRegistryService/SetSecret"
	secretSealLabel      = "wendy-secret-seal-v1"

	// BrokerAudience is the audience Wendy Cloud's brokers accept, and the one
	// the CLI and devices sign with.
	BrokerAudience = brokerAudience
	// MaxSecretValue bounds one secret value, in bytes.
	MaxSecretValue = 16 << 10
)

// Refusal codes of the app secret operations.
const (
	CodeSecretInvalid        = "secret-invalid"
	CodeValueInvalid         = "value-invalid"
	CodeRecipientNotApproved = "recipient-not-approved"
	CodeRecipientConflict    = "recipient-conflict"
)

// SecretRef names one version of one app secret. AppID is the id the app
// declares: free text, compared byte for byte.
type SecretRef struct {
	AppID   string
	Name    string
	Version int32
}

// scopeID is WrapScope.secret_version.
func (r SecretRef) scopeID() string {
	return r.AppID + "/" + r.Name + "/" + strconv.Itoa(int(r.Version))
}

func (r SecretRef) check() error {
	if r.AppID == "" || r.Version < 1 {
		return errors.New("a secret needs an app id and a version from 1")
	}
	if appconfig.ValidateEnvEntries([]string{r.Name + "="}) != nil || strings.Contains(r.Name, "=") || appconfig.IsAgentEnvName(r.Name) {
		return errors.New("secret name is not allowed: use letters, digits and _, not starting with a digit or with a reserved prefix")
	}
	return nil
}

func (r SecretRef) invalid(why string) error {
	return refuse(CodeSecretInvalid, fmt.Sprintf("Secret %s version %d does not verify: %s", r.Name, r.Version, why))
}

// SecretResource is the signed target.resource of SetSecret (WDY-4391).
func SecretResource(organizationID, appID string) string {
	return "org/" + organizationID + "/app/" + appID
}

func (r SecretRef) gcm(organizationID, keyID string, key []byte) (cipher.AEAD, []byte, error) {
	aad, err := appendAll([]byte(secretSealLabel), organizationID, r.AppID, r.Name, strconv.Itoa(int(r.Version)), keyID)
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

func validSecretValue(v []byte) bool {
	return len(v) <= MaxSecretValue && utf8.Valid(v) && bytes.IndexByte(v, 0) < 0
}

// SecretSession is the signed-in operator that creates and verifies secrets.
type SecretSession struct {
	OrganizationID string
	Principal      string // the operator's SPIFFE URI
	// Audience is the broker audience this client is configured with, which
	// SetSecret is signed for. Never a value Cloud serves with a secret.
	Audience string
	Anchors  []*x509.Certificate // SessionCAs
	Key      hpke.PrivateKey     // this machine's registered registry key
}

// check refuses a session that could not produce or recognize the canonical
// signed resource and audience.
func (s SecretSession) check() error {
	if id, err := uuid.Parse(s.OrganizationID); err != nil || id.String() != s.OrganizationID {
		return errors.New("the organization is not a canonical UUID")
	}
	if s.Audience == "" {
		return errors.New("no broker audience is configured")
	}
	return nil
}

func (s SecretSession) wrap(r SecretRef, key []byte, recipient string, publicKey []byte) (*cloudpbv2.KeyWrap, error) {
	w := Wrap{OrganizationID: s.OrganizationID, Scope: ScopeSecret, ScopeID: r.scopeID(), KeyID: KeyID(key), RecipientKind: RecipientUser, Recipient: recipient, RecipientKeyID: KeyID(publicKey)}
	enc, ciphertext, err := w.Seal(publicKey, key)
	if err != nil {
		return nil, err
	}
	return &cloudpbv2.KeyWrap{
		Scope:         &cloudpbv2.WrapScope{Scope: &cloudpbv2.WrapScope_SecretVersion{SecretVersion: w.ScopeID}, KeyId: w.KeyID},
		RecipientKind: cloudpbv2.RecipientKind_RECIPIENT_KIND_USER, Recipient: recipient, RecipientKeyId: w.RecipientKeyID,
		Suite: cloudpbv2.KemSuite_KEM_SUITE_MLKEM768_X25519, Enc: enc, Ciphertext: ciphertext,
	}, nil
}

// wrapAll wraps key to each of to, which reviewed returned.
func (s SecretSession) wrapAll(r SecretRef, key []byte, to []Recipient) (*cloudpbv2.AddWrapsRequest, error) {
	out := &cloudpbv2.AddWrapsRequest{OrganizationId: s.OrganizationID}
	for _, k := range to {
		w, err := s.wrap(r, key, k.Principal, k.PublicKey)
		if err != nil {
			return nil, err
		}
		out.Wraps = append(out.Wraps, w)
	}
	return out, nil
}

// reviewed returns this session's own key and the keys readerKeyIDs names, all
// verified in resp (GetRecipientKeys) as approved user sessions without a root
// conflict. Any other key refuses the whole list: nothing is ever wrapped to a
// waiting or conflicted session, a device or a key the operator did not see.
func (s SecretSession) reviewed(resp *cloudpbv2.GetRecipientKeysResponse, readerKeyIDs []string) (Recipient, []Recipient, error) {
	ownID := KeyID(s.Key.PublicKey().Bytes())
	keys, conflicted := VerifyRecipients(resp, s.Anchors, s.OrganizationID)
	byID := map[string]Recipient{}
	var self *Recipient
	for _, k := range keys {
		if !k.Device {
			byID[k.KeyID] = k
			if k.KeyID == ownID && k.Principal == s.Principal {
				self = &k
			}
		}
	}
	switch {
	case self == nil:
		return Recipient{}, nil, refuse(CodeNotRegistered, "This session's key is not registered for the app or does not verify")
	case conflicted[self.Principal]:
		return Recipient{}, nil, refuse(CodeRecipientConflict, "Your own sessions chain to two roots")
	case !self.Approved:
		return Recipient{}, nil, refuse(CodeRecipientNotApproved, "This session is waiting for approval. Approve it from one of your approved sessions first")
	}
	var readers []Recipient
	seen := map[string]bool{}
	for _, id := range readerKeyIDs {
		k, ok := byID[id]
		if ok && conflicted[k.Principal] {
			return Recipient{}, nil, refuse(CodeRecipientConflict, fmt.Sprintf("The sessions of recipient key %.12s chain to two roots", id))
		}
		if !ok || seen[id] || !k.Approved {
			return Recipient{}, nil, refuse(CodeRecipientNotApproved, fmt.Sprintf("Recipient key %.12s is not a verified approved session", id))
		}
		seen[id] = true
		readers = append(readers, k)
	}
	return *self, readers, nil
}

// NewSecret is a created secret version: Set, then Wraps, for the caller to
// sign and send.
type NewSecret struct {
	Set     *cloudpbv2.SetSecretRequest
	Wraps   *cloudpbv2.AddWrapsRequest
	KeyID   string
	Readers []Recipient // the reviewed keys, in the order asked
}

// Create seals value as version r under a fresh secret key and wraps that key
// to this session's own key and to exactly readerKeyIDs, the sessions the
// operator reviewed. Each must verify in resp (GetRecipientKeys) as an
// approved user session, and so must this session's own key, listed or not:
// nothing is wrapped to a waiting or conflicted session. There is never a
// custodian wrap. The caller clears value.
func (s SecretSession) Create(resp *cloudpbv2.GetRecipientKeysResponse, r SecretRef, value []byte, readerKeyIDs []string) (*NewSecret, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	if err := r.check(); err != nil {
		return nil, refuse(CodeValueInvalid, err.Error())
	}
	if !validSecretValue(value) {
		return nil, refuse(CodeValueInvalid, "A secret value must be UTF-8 text without NUL, at most 16 KiB")
	}
	self, readers, err := s.reviewed(resp, readerKeyIDs)
	if err != nil {
		return nil, err
	}
	key := NewKey()
	defer clear(key)
	to := []Recipient{self}
	for _, k := range readers {
		if k.KeyID != self.KeyID {
			to = append(to, k)
		}
	}
	wraps, err := s.wrapAll(r, key, to)
	if err != nil {
		return nil, err
	}
	sealed, err := s.seal(r, key, value)
	if err != nil {
		return nil, err
	}
	return &NewSecret{
		KeyID: sealed.GetSecretKeyId(), Wraps: wraps, Readers: readers,
		Set: &cloudpbv2.SetSecretRequest{OrganizationId: s.OrganizationID, Value: sealed},
	}, nil
}

func (s SecretSession) seal(r SecretRef, key, value []byte) (*cloudpbv2.SealedSecret, error) {
	keyID := KeyID(key)
	gcm, aad, err := r.gcm(s.OrganizationID, keyID, key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, nonceSize)
	rand.Read(nonce)
	return &cloudpbv2.SealedSecret{
		AppId: r.AppID, Name: r.Name, Version: r.Version, SecretKeyId: keyID, Nonce: nonce, Ciphertext: gcm.Seal(nil, nonce, value, aad),
	}, nil
}

// VerifiedSecret holds the signed ciphertext and the session wrap that opened it.
type VerifiedSecret struct {
	KeyID    string
	SetBy    string // the setter's SPIFFE URI
	SignedAt time.Time
	Sealed   *cloudpbv2.SealedSecret
	Wrap     *cloudpbv2.KeyWrap
	grantID  string
}

// verifySet runs the checks on a SignedSecretVersion that need no key:
// the JWS, chain, tenant, audience, operation, payload, scope and resource.
func (s SecretSession) verifySet(v *cloudpbv2.SignedSecretVersion, r SecretRef) (*VerifiedSecret, *cloudpbv2.SealedSecret, error) {
	principal, resource, err := setterOf(v.GetSetRequest(), s.Audience)
	if err != nil {
		return nil, nil, err
	}
	id, err := certs.ParsePrincipal(principal)
	if err != nil {
		return nil, nil, errors.New("invalid secret signer")
	}
	if id.EntityType == certs.EntityAsset {
		return s.verifyDeviceSet(v, r, principal, resource)
	}
	if id.EntityType != certs.EntityUser {
		return nil, nil, errors.New("invalid secret signer")
	}
	out := &VerifiedSecret{SetBy: principal}
	payload, err := s.verifySecretStatement(v.GetSetRequest(), v.GetChainDer(), principal, setSecretPayloadType, setSecretOperation, &out.SignedAt)
	if err != nil {
		return nil, nil, err
	}
	var req cloudpbv2.SetSecretRequest
	if err := decodeSecretStatement(payload, &req); err != nil {
		return nil, nil, err
	}
	value := req.GetValue()
	if value == nil || len(value.ProtoReflect().GetUnknown()) != 0 {
		return nil, nil, errors.New("the signed request has no canonical secret value")
	}
	if req.GetOrganizationId() != s.OrganizationID {
		return nil, nil, errors.New("the signed request is for another organization")
	}
	if value.GetAppId() != r.AppID || value.GetName() != r.Name || value.GetVersion() != r.Version {
		return nil, nil, errors.New("the signed request is for another secret")
	}
	if resource != SecretResource(s.OrganizationID, value.GetAppId()) {
		return nil, nil, errors.New("the signed resource is not this app")
	}
	out.KeyID = value.GetSecretKeyId()
	return out, value, nil
}

// setterOf reads the leaf identity and target.resource a SignedRequest
// carries. Neither is trusted until verifySigned accepts the request.
func setterOf(req *cloudpbv2.SignedRequest, audience string) (principal, resource string, err error) {
	malformed := errors.New("the signed request is malformed")
	parts := strings.Split(string(req.GetSignature()), ".")
	if len(req.GetSignature()) > maxRegistrationJWS || len(parts) != 3 {
		return "", "", malformed
	}
	rawHeader, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", "", malformed
	}
	var header struct {
		X5C [][]byte `json:"x5c"`
	}
	if err := json.Unmarshal(rawHeader, &header); err != nil || len(header.X5C) != 1 {
		return "", "", malformed
	}
	leaf, err := x509.ParseCertificate(header.X5C[0])
	if err != nil {
		return "", "", malformed
	}
	principal, ok := certs.TenantPrincipalFromCert(leaf)
	rawClaims, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !ok {
		return "", "", malformed
	}
	claims, err := parseClaims(rawClaims, audience)
	return principal, claims.Target.Resource, err
}

// openSealed checks that key is the signed secret key and that the value
// opens with it.
func (s SecretSession) openSealed(v *cloudpbv2.SealedSecret, r SecretRef, key []byte) error {
	value, err := s.unseal(v, r, key)
	clear(value)
	return err
}

func (s SecretSession) unseal(v *cloudpbv2.SealedSecret, r SecretRef, key []byte) ([]byte, error) {
	return r.OpenValue(s.OrganizationID, v, key)
}

// OpenValue opens a sealed value after the caller validates its source and wrap.
func (r SecretRef) OpenValue(organizationID string, v *cloudpbv2.SealedSecret, key []byte) ([]byte, error) {
	if len(key) != KeySize || KeyID(key) != v.GetSecretKeyId() {
		return nil, errors.New("the key is not the signed one")
	}
	gcm, aad, err := r.gcm(organizationID, v.GetSecretKeyId(), key)
	if err != nil || len(v.GetNonce()) != nonceSize {
		return nil, errors.New("the value does not open")
	}
	value, err := gcm.Open(nil, v.GetNonce(), v.GetCiphertext(), aad)
	if err != nil {
		return nil, errors.New("the value does not open")
	}
	if !validSecretValue(value) {
		clear(value)
		return nil, errors.New("the value is not allowed")
	}
	return value, nil
}

// Verify runs every check of SignedSecretVersion on the one version in resp
// (GetMyWraps at r's scope) and opens it with this session's wrap. A custodian
// wrap refuses the version.
func (s SecretSession) Verify(resp *cloudpbv2.GetMyWrapsResponse, r SecretRef) (*VerifiedSecret, error) {
	v, key, err := s.open(resp, r)
	clear(key)
	return v, err
}

// open is Verify that also returns the secret key. The caller clears it.
func (s SecretSession) open(resp *cloudpbv2.GetMyWrapsResponse, r SecretRef) (*VerifiedSecret, []byte, error) {
	if err := s.check(); err != nil {
		return nil, nil, err
	}
	if err := r.check(); err != nil {
		return nil, nil, refuse(CodeSecretInvalid, err.Error())
	}
	myKeyID := KeyID(s.Key.PublicKey().Bytes())
	var mine []*cloudpbv2.KeyWrap
	for _, w := range resp.GetWraps() {
		if w.GetRecipientKind() == cloudpbv2.RecipientKind_RECIPIENT_KIND_CUSTODIAN {
			return nil, nil, r.invalid("it is wrapped to a custodian key. Report it and set the secret again")
		}
		if w.GetRecipientKeyId() == myKeyID {
			mine = append(mine, w)
		}
	}
	if len(mine) == 0 {
		return nil, nil, refuse(CodeNoWrap, fmt.Sprintf("This session has no copy of secret %s version %d", r.Name, r.Version))
	}
	if len(resp.GetSecretVersions()) != 1 {
		return nil, nil, r.invalid("Cloud did not return exactly one signed version")
	}
	v, sealed, err := s.verifySet(resp.GetSecretVersions()[0], r)
	if err != nil {
		return nil, nil, r.invalid(err.Error())
	}
	for _, w := range mine {
		if w.GetScope().GetSecretVersion() != r.scopeID() || w.GetScope().GetKeyId() != v.KeyID {
			continue
		}
		key, err := Wrap{OrganizationID: s.OrganizationID, Scope: ScopeSecret, ScopeID: r.scopeID(), KeyID: v.KeyID, RecipientKind: RecipientUser, Recipient: s.Principal, RecipientKeyID: myKeyID}.Open(s.Key, w.GetEnc(), w.GetCiphertext())
		if err != nil {
			continue
		}
		if err := s.openSealed(sealed, r, key); err != nil {
			clear(key)
			return nil, nil, r.invalid(err.Error())
		}
		v.Sealed, v.Wrap = sealed, w
		return v, key, nil
	}
	return nil, nil, r.invalid("this session's copy of the key is not the signed one")
}

// SecretGrant gives reviewed sessions access to an existing secret version:
// Wraps, for the caller to sign and send.
type SecretGrant struct {
	Wraps   *cloudpbv2.AddWrapsRequest
	Secret  *VerifiedSecret
	Readers []Recipient // the reviewed keys, in the order asked
}

// Grant wraps the key of the existing version r to exactly readerKeyIDs, other
// sessions the operator reviewed in keys (GetRecipientKeys). This session must
// be approved and hold the version, and held (GetMyWraps at r's scope) must
// pass every check of Verify first. The version and its value stay unchanged.
func (s SecretSession) Grant(held *cloudpbv2.GetMyWrapsResponse, keys *cloudpbv2.GetRecipientKeysResponse, r SecretRef, readerKeyIDs []string) (*SecretGrant, error) {
	v, key, err := s.open(held, r)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	self, readers, err := s.reviewed(keys, readerKeyIDs)
	if err != nil {
		return nil, err
	}
	if len(readers) == 0 || slices.Contains(readerKeyIDs, self.KeyID) {
		return nil, refuse(CodeRecipientNotApproved, "Choose at least one session, other than this one, to give access to")
	}
	wraps, err := s.wrapAll(r, key, readers)
	if err != nil {
		return nil, err
	}
	return &SecretGrant{Wraps: wraps, Secret: v, Readers: readers}, nil
}
