package browserauth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/mldsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/clockskew"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
)

// ErrStorage marks failures from the host credential store. Callers can distinguish
// an unavailable keychain from an expired login without parsing the host's text.
var ErrStorage = errors.New("credential store unavailable")

func storageError(err error) error {
	if err == nil || errors.Is(err, ErrStorage) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrStorage, err)
}

// CredentialStore is implemented by the browser worker. Credentials are never
// returned through the UI's request/reply channel.
type CredentialStore interface {
	Load() ([]byte, error)
	Save([]byte) error
	Clear() error
}

// WrappedKeyStore is a CredentialStore that keeps the operator key out of the
// session record (WDY-3920). SaveWrapped stores the session without the key and
// wraps the key's ML-DSA seed under a key the store cannot export, with aad as
// the additional data; LoadKey unwraps it. The browser worker implements it, as
// the console does; Session writes version 1 records (key inline) only to
// stores without it.
type WrappedKeyStore interface {
	CredentialStore
	SaveWrapped(session, seed []byte, aad string) error
	LoadKey(aad string) ([]byte, error)
}
type savedSession struct {
	KeyReference []byte                 `json:"keyReference,omitempty"`
	Version      int                    `json:"version"`
	Issuer       string                 `json:"issuer"`
	PrivateKey   string                 `json:"privateKey,omitempty"`
	Certificate  config.CertificateInfo `json:"certificate"`
	Tokens       token                  `json:"tokens"`
	Profile      Profile                `json:"profile"`
}

// Native accounts reserve a credential slot for one key policy. Recheck
// before each mutation. Credential stores still require a single writer.
func (s *Session) checkSlot() error {
	if s.Store == nil || (!s.Native && s.Keys == nil) {
		return nil
	}
	raw, err := s.Store.Load()
	if err != nil {
		return storageError(err)
	}
	if len(raw) == 0 {
		return nil
	}
	return storageError(s.checkRecord(raw))
}

var errCorruptRecord = errors.New("saved sign-in is damaged. Sign out to clear it, then sign in again")

// Read top-level fields in order so a truncated record cannot hide an
// already recognizable signing policy. Never clear another policy's slot,
// including one written by a newer SDK.
func (s *Session) checkRecord(raw []byte) error {
	incompatible := errors.New("incompatible credential slot for operator signing policy")
	if len(raw) > 1<<20 {
		return storageError(incompatible)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := decoder.Token(); err != nil || tok != json.Delim('{') {
		return errCorruptRecord
	}
	version := 0
	for decoder.More() {
		name, err := decoder.Token()
		if err != nil {
			return errCorruptRecord
		}
		field, ok := name.(string)
		if !ok {
			return errCorruptRecord
		}
		switch {
		case strings.EqualFold(field, "version"):
			if err := decoder.Decode(&version); err != nil {
				return errCorruptRecord
			}
			if version > 3 || (version > 0 && (version == 3) != (s.Keys != nil)) {
				return storageError(incompatible)
			}
		case strings.EqualFold(field, "keyReference") && s.Keys == nil:
			return storageError(incompatible)
		default:
			var ignored json.RawMessage
			if err := decoder.Decode(&ignored); err != nil {
				return errCorruptRecord
			}
		}
	}
	if version < 1 || !json.Valid(raw) {
		return errCorruptRecord
	}
	return nil
}

func (s *Session) saveLocked() error {
	// A sign-in is saved only with its certificate (CompleteRedirectBeforeCertificate).
	if s.Store == nil || s.certificate.PemCertificate == "" {
		return nil
	}
	if err := s.checkSlot(); err != nil {
		return err
	}
	saved := savedSession{Version: 1, Issuer: s.meta.Issuer, PrivateKey: s.privatePEM, Certificate: s.certificate, Tokens: s.tokens, Profile: s.profile}
	if s.Keys != nil {
		if len(s.keyReference) == 0 || saved.PrivateKey != "" || saved.Certificate.PemPrivateKey != "" {
			return storageError(errors.New("invalid opaque operator session"))
		}
		saved.Version, saved.KeyReference = 3, s.keyReference
	} else if wrapped, ok := s.Store.(WrappedKeyStore); ok {
		return saveWrapped(wrapped, saved, s.key)
	}
	raw, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	return storageError(s.Store.Save(raw))
}

// keyAAD binds a wrapped seed to its tenant and operator, as the console's
// record id does: a seed moved into another operator's slot does not unwrap.
func keyAAD(p Profile) string { return "operator-key:" + p.Tenant + ":" + p.Subject }

// saveWrapped writes a version 2 record: the session without the operator key,
// and the key's ML-DSA-65 seed for the store to wrap.
func saveWrapped(store WrappedKeyStore, saved savedSession, key crypto.Signer) error {
	sk, ok := key.(*mldsa.PrivateKey)
	if !ok || sk.PublicKey().Parameters() != mldsa.MLDSA65() {
		return errors.New("Operator key is not ML-DSA-65")
	}
	saved.Version, saved.PrivateKey, saved.Certificate.PemPrivateKey = 2, "", ""
	raw, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	seed := sk.Bytes()
	defer clear(seed)
	return storageError(store.SaveWrapped(raw, seed, keyAAD(saved.Profile)))
}

// loadWrappedKey unwraps the operator's seed and returns the key as the
// PKCS#8 PEM the rest of the session uses.
func loadWrappedKey(store WrappedKeyStore, p Profile) (string, error) {
	seed, err := store.LoadKey(keyAAD(p))
	if err != nil {
		return "", storageError(err)
	}
	defer clear(seed)
	sk, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(sk)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), nil
}
func (s *Session) refreshCloudToken(ctx context.Context) error {
	expiry, _ := time.Parse(time.RFC3339, s.profile.Expires)
	if time.Until(expiry) >= time.Minute {
		return nil
	}
	return s.rotateCloudToken(ctx)
}

// rotateCloudToken exchanges the refresh token now, whatever the access token's
// remaining lifetime. The issuer rotates the refresh token on every exchange.
func (s *Session) rotateCloudToken(ctx context.Context) error {
	refreshed, err := s.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {s.tokens.Refresh}, "resource": {s.settings().CloudResource}})
	if err != nil {
		return err
	}
	// The old refresh token is spent: save the new one before anything else
	// can fail. The access token stays the verified one until this one is,
	// and the cleared expiry makes the next use renew.
	s.tokens.Refresh, s.profile.Expires = refreshed.Refresh, ""
	if err = s.saveLocked(); err != nil {
		return err
	}
	claims, err := s.verifyAccess(ctx, refreshed.Access, s.settings().CloudResource)
	if err != nil {
		return err
	}
	if claims["sub"] != s.profile.Subject || claims["tenant_uuid"] != s.profile.Tenant {
		return errors.New("Refreshed session identity changed")
	}
	if refreshed.ID == "" {
		refreshed.ID = s.tokens.ID
	}
	s.tokens = refreshed
	s.profile.Expires = time.Now().Add(time.Duration(refreshed.Expires) * time.Second).UTC().Format(time.RFC3339)
	return s.saveLocked()
}
func (s *Session) Restore(ctx context.Context) (*Profile, error) {
	return s.restore(ctx, false)
}

// RestoreRotated restores like Restore but always exchanges the refresh token
// once first. If that exchange fails, the restore fails; the saved access token
// is never used instead. A stolen refresh token that was already used makes the
// issuer revoke the family, so this restore fails and the theft surfaces.
func (s *Session) RestoreRotated(ctx context.Context) (*Profile, error) {
	return s.restore(ctx, true)
}

func (s *Session) restore(ctx context.Context, rotate bool) (*Profile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Store == nil {
		return nil, nil
	}
	raw, err := s.Store.Load()
	if err != nil {
		return nil, fmt.Errorf("Could not read saved sign-in: %w", storageError(err))
	}
	if len(raw) == 0 {
		s.clearLocked()
		return nil, nil
	}
	if s.Native || s.Keys != nil {
		if err := s.checkRecord(raw); err != nil {
			if err == errCorruptRecord {
				return nil, failure.Wrap(err, failure.AuthenticationRequired, failure.SignIn)
			}
			return nil, err
		}
	}
	var saved savedSession
	if len(raw) > 1<<20 || json.Unmarshal(raw, &saved) != nil || saved.Version < 1 || saved.Version > 3 || !s.validIssuer(saved.Issuer) || saved.Tokens.Refresh == "" || saved.Tokens.Access == "" || !canonicalUUID(saved.Profile.Tenant) || saved.Profile.Subject == "" {
		return nil, failure.Wrap(errors.New("Saved sign-in is invalid. Sign in again"), failure.AuthenticationRequired, failure.SignIn)
	}
	if (saved.Version == 3) != (s.Keys != nil) || (saved.Version != 3 && len(saved.KeyReference) != 0) {
		return nil, storageError(errors.New("incompatible credential slot for operator signing policy"))
	}
	wrapped, canWrap := s.Store.(WrappedKeyStore)
	if saved.Version == 2 {
		if !canWrap || saved.PrivateKey != "" || saved.Certificate.PemPrivateKey != "" {
			return nil, failure.Wrap(errors.New("Saved sign-in is invalid. Sign in again"), failure.AuthenticationRequired, failure.SignIn)
		}
		if saved.PrivateKey, err = loadWrappedKey(wrapped, saved.Profile); err != nil {
			if errors.Is(err, ErrStorage) {
				return nil, err
			}
			return nil, failure.Wrap(errors.New("Saved operator key is invalid. Sign in again"), failure.AuthenticationRequired, failure.SignIn)
		}
		saved.Certificate.PemPrivateKey = saved.PrivateKey
	}
	var key crypto.Signer
	if saved.Version == 3 {
		if saved.PrivateKey != "" || saved.Certificate.PemPrivateKey != "" || len(saved.KeyReference) == 0 || len(saved.KeyReference) > 128<<10 {
			return nil, storageError(errors.New("invalid opaque operator session"))
		}
		signer, e := s.Keys.RestoreSigner(bytes.Clone(saved.KeyReference))
		key, err = checkedSigner(signer, saved.KeyReference, e)
		if err != nil {
			return nil, err
		}
	} else {
		key, err = certs.ParseSigningPrivateKeyPEM([]byte(saved.PrivateKey))
	}
	if err != nil {
		return nil, failure.Wrap(errors.New("Saved operator key is invalid. Sign in again"), failure.AuthenticationRequired, failure.SignIn)
	}
	_, _, leaf, err := splitCertificateChainPEM([]byte(saved.Certificate.PemCertificate))
	if err != nil {
		return nil, failure.Wrap(errors.New("Saved certificate is invalid. Sign in again"), failure.AuthenticationRequired, failure.SignIn)
	}
	pub, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		return nil, err
	}
	got, err := x509.MarshalPKIXPublicKey(leaf.PublicKey)
	expected := "spiffe://wendy.sh/tenant/" + saved.Profile.Tenant + "/operator/" + saved.Profile.Subject
	matches := 0
	for _, uri := range leaf.URIs {
		if uri.String() == expected {
			matches++
		}
	}
	if err != nil || !bytes.Equal(pub, got) || matches != 1 || saved.Certificate.PrincipalURI != expected || saved.Certificate.PemPrivateKey != saved.PrivateKey {
		return nil, failure.Wrap(errors.New("Saved certificate does not match the operator. Sign in again"), failure.AuthenticationRequired, failure.SignIn)
	}
	if saved.Version == 1 && canWrap {
		// A record from before wrapped custody holds the key in plaintext.
		// Replacing it removes the plaintext, whatever the rest of the restore does.
		if err = saveWrapped(wrapped, saved, key); err != nil {
			return nil, fmt.Errorf("Could not protect the saved operator key: %w", err)
		}
		log.Print("Saved operator key moved into wrapped storage; the plaintext copy was removed")
	}
	// A platform signup can reissue an expired leaf after a verified,
	// sender-constrained identity exchange. Never use the expired leaf for TLS.
	if err := clockskew.Window("saved certificate", leaf.NotBefore, leaf.NotAfter, time.Now()); err != nil && !(s.Keys != nil && clockskew.Passed(leaf.NotAfter, time.Now()) && leaf.NotBefore.Before(leaf.NotAfter)) {
		return nil, fmt.Errorf("%w. If this computer's clock is right, sign in again", err)
	}
	meta, err := s.discover(ctx, saved.Issuer)
	if err != nil {
		return nil, fmt.Errorf("Could not restore sign-in. Your saved credentials are still stored: %w", err)
	}
	// Validate into a temporary session; a failed restore cannot replace an
	// authenticated in-memory identity. Store is shared to retain token rotation.
	restored := &Session{Keys: s.Keys, Native: s.Native, keyReference: saved.KeyReference, Settings: s.Settings, Client: s.Client, Store: s.Store, RequireHostedMCPPolicy: s.RequireHostedMCPPolicy, meta: meta, key: key, privatePEM: saved.PrivateKey, certificate: saved.Certificate, tokens: saved.Tokens, profile: saved.Profile}
	// Rotation can spend the active token even if this restore later fails.
	// Drop only that stale snapshot. A successful restore installs the new
	// token before this check, and unrelated active logins are unaffected.
	defer func() {
		if s.tokens.Refresh == saved.Tokens.Refresh && restored.tokens.Refresh != saved.Tokens.Refresh {
			s.clearLocked()
		}
	}()
	if err = restored.refreshNative(ctx, leaf, rotate); err != nil {
		return nil, fmt.Errorf("Could not restore sign-in: %w", err)
	}
	claims, err := restored.verifyAccess(ctx, restored.tokens.Access, s.settings().CloudResource)
	if err != nil {
		return nil, err
	}
	if claims["sub"] != saved.Profile.Subject || claims["tenant_uuid"] != saved.Profile.Tenant {
		return nil, errors.New("Saved sign-in identity does not match its token")
	}
	s.keyReference = saved.KeyReference
	s.meta = restored.meta
	s.key = key
	s.privatePEM = saved.PrivateKey
	s.certificate = restored.certificate
	s.liteCertificate = config.CertificateInfo{}
	s.tokens = restored.tokens
	s.profile = restored.profile
	p := s.profile
	return &p, nil
}
func (s *Session) clearLocked() {
	s.key = nil
	s.keyReference = nil
	s.privatePEM = ""
	s.tokens = token{}
	s.certificate = config.CertificateInfo{}
	s.liteCertificate = config.CertificateInfo{}
	s.profile = Profile{}
	s.state = ""
	s.verifier = ""
	s.redirect = ""
	s.meta = metadata{}
}

// RevokeTimeout bounds how long SignOut waits on the issuer's revocation endpoint.
const RevokeTimeout = 3 * time.Second

// IDTokenHint returns the signed-in session's latest ID token for the issuer's
// logout id_token_hint, or "" when there is none.
func (s *Session) IDTokenHint() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, t := s.slotTokensLocked()
	return t.ID
}

// slotTokensLocked returns the session's issuer and tokens, from memory or, in
// a worker that has not restored the session yet, from the saved record.
func (s *Session) slotTokensLocked() (string, token) {
	if s.tokens.Refresh != "" || s.Store == nil {
		return s.meta.Issuer, s.tokens
	}
	var saved savedSession
	raw, err := s.Store.Load()
	if err != nil || len(raw) > 1<<20 || json.Unmarshal(raw, &saved) != nil || !s.validIssuer(saved.Issuer) {
		return "", token{}
	}
	return saved.Issuer, saved.Tokens
}

// SignOut revokes the session's refresh token family at the issuer, waiting at
// most RevokeTimeout, then forgets the session. A failed revocation does not
// stop the local sign-out; the family then lives until it expires or the
// issuer's logout revokes it.
func (s *Session) SignOut(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Only explicit sign-out may discard a readable but corrupt record.
	if err := s.checkSlot(); err != nil && !errors.Is(err, errCorruptRecord) {
		return err
	}
	if issuer, t := s.slotTokensLocked(); issuer != "" && t.Refresh != "" {
		if err := s.revokeLocked(ctx, issuer, t.Refresh); err != nil {
			log.Printf("Could not revoke the refresh token at sign-out: %v", err)
		}
	}
	// A deferred sign-in has saved nothing yet, and the store's current slot
	// may still be another organization's: leave it.
	if s.Store != nil && s.pendingLocked() == nil {
		if err := s.Store.Clear(); err != nil {
			return fmt.Errorf("Could not remove saved sign-in: %w", storageError(err))
		}
	}
	s.clearLocked()
	return nil
}

// revokeLocked posts the refresh token to the issuer's RFC 7009 endpoint, which
// revokes its whole family. A public client needs no proof beyond client_id.
func (s *Session) revokeLocked(ctx context.Context, issuer, refresh string) error {
	ctx, cancel := context.WithTimeout(ctx, RevokeTimeout)
	defer cancel()
	form := url.Values{"client_id": {s.settings().ClientID}, "token": {refresh}, "token_type_hint": {"refresh_token"}}
	_, r, err := s.request(ctx, "POST", issuer+"/oauth2/revoke", form.Encode(), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if err != nil {
		return err
	}
	if r.StatusCode != 200 {
		return fmt.Errorf("Revocation returned %d", r.StatusCode)
	}
	return nil
}
