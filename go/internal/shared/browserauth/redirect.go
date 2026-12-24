package browserauth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/mldsa"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

const RedirectLifetime = 10 * time.Minute

// MaxRedirectRecord bounds one stored transaction. MAX_BYTES in
// web-client/public/wendy-credentials.js must match it.
const MaxRedirectRecord = 8192

// PendingStore owns private PKCE transactions, separately from saved sessions.
// Put must persist before returning. Take must atomically delete before returning
// the bytes, even if decoding or callback validation will subsequently fail.
// Implementations must bound record count/size and clean up expired records.
// Neither records nor their contents may be returned to the embedding page.
type PendingStore interface {
	Put(handle string, record []byte) error
	Take(handle string) ([]byte, error)
	Delete(handle string) error
}

type RedirectStart struct {
	URL     string `json:"url"`
	Pending string `json:"pending"`
}

type RedirectCallback struct {
	Pending  string `json:"pending"`
	Redirect string `json:"redirect"`
	Code     string `json:"code"`
	State    string `json:"state"`
	Issuer   string `json:"issuer"`
	Error    string `json:"error,omitempty"`
}

// No token or discovered endpoint is persisted here. Seed is the operator key
// prepared at begin, if asked for: the record is wrapped like the saved
// session's key and is deleted by Take, Delete or expiry, so the key serves this
// one sign-in. An empty Issuer means universal login; the callback must still
// name a trusted realm.
type redirectTransaction struct {
	Version                int       `json:"version"`
	Verifier               string    `json:"verifier"`
	State                  string    `json:"state"`
	Issuer                 string    `json:"issuer"`
	Redirect               string    `json:"redirect"`
	Started                time.Time `json:"started"`
	Settings               Settings  `json:"settings"`
	RequireHostedMCPPolicy bool      `json:"require_hosted_mcp_policy"`
	Seed                   []byte    `json:"seed,omitempty"`
}

// validRedirect accepts only the form the callback page reports back,
// location.origin + location.pathname, because CompleteRedirect compares the
// two exactly. A form the browser would rewrite fails here, before the login.
func validRedirect(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 2048 && canonicalHost(u.Scheme, u.Host) && raw == u.Scheme+"://"+u.Host+u.Path && u.User == nil && u.Path == "/auth/callback" && u.RawPath == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && u.Opaque == "" && (u.Scheme == "https" || u.Scheme == "http" && u.Host == "localhost:5173")
}

// canonicalHost rejects what location.origin would not reproduce: upper-case
// or non-ASCII names, IP literals in brackets, and empty, zero-padded or
// default ports.
func canonicalHost(scheme, host string) bool {
	name, port, hasPort := strings.Cut(host, ":")
	if name == "" || strings.ContainsFunc(name, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_')
	}) {
		return false
	}
	if !hasPort {
		return true
	}
	n, err := strconv.Atoi(port)
	return err == nil && port[0] != '0' && n <= 65535 && !(scheme == "https" && n == 443)
}

func validPendingSecret(raw string) bool {
	b, err := base64.RawURLEncoding.DecodeString(raw)
	defer clear(b)
	return err == nil && len(b) == 32 && base64.RawURLEncoding.EncodeToString(b) == raw
}

// BeginRedirect returns an authorize URL only after durable storage succeeds.
// It leaves any current session or legacy Begin attempt untouched.
func (s *Session) BeginRedirect(ctx context.Context, email, issuer, redirect string) (RedirectStart, error) {
	return s.beginRedirect(ctx, email, issuer, redirect, false)
}

// BeginRedirectWithKey is BeginRedirect that also generates the operator key,
// alongside the realm lookup, and keeps it with the pending sign-in, so that
// completing it starts with the code exchange.
func (s *Session) BeginRedirectWithKey(ctx context.Context, email, issuer, redirect string) (RedirectStart, error) {
	return s.beginRedirect(ctx, email, issuer, redirect, true)
}

func (s *Session) beginRedirect(ctx context.Context, email, issuer, redirect string, prepareKey bool) (RedirectStart, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Pending == nil {
		return RedirectStart{}, errors.New("Browser pending sign-in storage is unavailable")
	}
	var seed []byte
	var keyErr error
	var generated sync.WaitGroup
	if prepareKey {
		generated.Go(func() {
			var key *mldsa.PrivateKey
			if key, keyErr = mldsa.GenerateKey(mldsa.MLDSA65()); keyErr == nil {
				seed = key.Bytes()
			}
		})
	}
	_, authorize, pending, err := s.prepareLogin(ctx, email, issuer, redirect)
	generated.Wait()
	defer clear(seed)
	if err != nil {
		return RedirectStart{}, err
	}
	if keyErr != nil {
		return RedirectStart{}, keyErr
	}
	pending.Seed = seed
	record, err := json.Marshal(pending)
	if err != nil {
		return RedirectStart{}, err
	}
	defer clear(record)
	if len(record) > MaxRedirectRecord {
		return RedirectStart{}, errors.New("Pending sign-in is too large")
	}
	handle := random()
	if err := s.Pending.Put(handle, record); err != nil {
		return RedirectStart{}, fmt.Errorf("Could not save pending sign-in: %w", err)
	}
	return RedirectStart{URL: authorize, Pending: handle}, nil
}

// CompleteRedirect consumes the transaction exactly once, including invalid and
// error callbacks. All local bindings are checked before discovery or exchange.
func (s *Session) CompleteRedirect(ctx context.Context, callback RedirectCallback) (Profile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	attempt, err := s.redirectAttempt(callback)
	if err != nil {
		return Profile{}, err
	}
	profile, err := attempt.completeLogin(ctx, callback.Code, callback.Issuer)
	if err != nil {
		return Profile{}, err
	}
	s.adopt(attempt)
	return profile, nil
}

// CompleteRedirectBeforeCertificate is CompleteRedirect that returns once the
// Cloud token is verified, before the operator certificate is issued. Nothing is
// saved until the certificate is: until then the sign-in lives only in memory,
// Unsaved serves reads, and Certificate waits for (or retries) the certificate.
func (s *Session) CompleteRedirectBeforeCertificate(ctx context.Context, callback RedirectCallback) (Profile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	attempt, err := s.redirectAttempt(callback)
	if err != nil {
		return Profile{}, err
	}
	// The certificate outlives this call, so not its context.
	certCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), CertificateTimeout)
	cloud, profile, certificate, err := attempt.completeTokens(ctx, certCtx, callback.Code, callback.Issuer)
	if err != nil {
		cancel()
		return Profile{}, err
	}
	attempt.tokens, attempt.profile = cloud, profile
	s.adopt(attempt)
	s.awaitCertificateLocked(certificate, cancel)
	return profile, nil
}

// CertificateTimeout bounds one certificate request made after the sign-in returned.
const CertificateTimeout = 35 * time.Second

// certificateFlight is a sign-in whose certificate is not stored yet.
type certificateFlight struct {
	key  crypto.Signer
	done chan struct{} // closed once err is final
	err  error
}

// awaitCertificateLocked stores the certificate for the current sign-in when it
// arrives, unless that sign-in was replaced or signed out in the meantime.
func (s *Session) awaitCertificateLocked(certificate <-chan certificateResult, cancel context.CancelFunc) {
	f := &certificateFlight{key: s.key, done: make(chan struct{})}
	s.flight = f
	go func() {
		r := <-certificate
		cancel()
		s.mu.Lock()
		defer s.mu.Unlock()
		err := r.err
		if err == nil && s.key != f.key {
			err = errReplaced
		}
		if err == nil {
			s.certificate = r.certificate
			s.profile.Principal = r.certificate.PrincipalURI
			if err = s.saveLocked(); err != nil {
				s.certificate, s.profile.Principal = config.CertificateInfo{}, ""
				err = fmt.Errorf("Could not remember this sign-in: %w", err)
			}
		}
		f.err = err
		close(f.done)
	}()
}

// pendingLocked is the current sign-in's certificate flight, if it has no
// certificate yet.
func (s *Session) pendingLocked() *certificateFlight {
	if s.flight == nil || s.key == nil || s.flight.key != s.key || s.certificate.PemCertificate != "" {
		return nil
	}
	return s.flight
}

// Certificate waits until the current sign-in's certificate is stored and
// returns its profile. After a failed request, retry asks pki-core again with a
// fresh identity token; without it the failure is returned again. If another
// sign-in replaced the deferred one, it fails rather than answer for that one.
func (s *Session) Certificate(ctx context.Context, retry bool) (Profile, error) {
	s.mu.Lock()
	f := s.flight
	if f == nil {
		defer s.mu.Unlock()
		if s.key == nil || s.certificate.PemCertificate == "" {
			return Profile{}, errors.New("Sign in with Wendy first")
		}
		return s.profile, nil
	}
	select {
	case <-f.done:
		if retry && f.err != nil && f == s.pendingLocked() {
			if err := s.retryCertificateLocked(ctx); err != nil {
				s.mu.Unlock()
				return Profile{}, err
			}
			f = s.flight
		}
	default:
	}
	s.mu.Unlock()
	select {
	case <-f.done:
	case <-ctx.Done():
		return Profile{}, ctx.Err()
	}
	if f.err != nil {
		return Profile{}, f.err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.key != f.key {
		return Profile{}, errReplaced
	}
	return s.profile, nil
}

var errReplaced = errors.New("This sign-in was replaced before its certificate arrived")

func (s *Session) retryCertificateLocked(ctx context.Context) error {
	identity, err := s.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {s.tokens.Refresh}, "resource": {s.settings().IdentityResource}})
	if err != nil {
		return err
	}
	// The spent refresh token is replaced; the Cloud access token stays.
	s.tokens.Refresh = identity.Refresh
	claims, err := s.verifyAccess(ctx, identity.Access, s.settings().IdentityResource)
	if err != nil {
		return err
	}
	if claims["sub"] != s.profile.Subject || claims["tenant_uuid"] != s.profile.Tenant {
		return errors.New("Identity token identity changed")
	}
	certCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), CertificateTimeout)
	s.awaitCertificateLocked(s.requestCertificate(certCtx, identity.Access, s.profile.Tenant, s.profile.Subject), cancel)
	return nil
}

// Unsaved returns the current sign-in while its certificate is pending, if it
// is the named operator (empty names match): its Cloud token and key serve
// reads and DPoP proofs, never operator signatures.
func (s *Session) Unsaved(tenant, subject string) (Profile, string, crypto.Signer, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingLocked() == nil || tenant != "" && tenant != s.profile.Tenant || subject != "" && subject != s.profile.Subject {
		return Profile{}, "", nil, false
	}
	return s.profile, s.tokens.Access, s.key, true
}

func (s *Session) adopt(attempt *Session) {
	s.flight = nil
	s.meta, s.key, s.privatePEM = attempt.meta, attempt.key, attempt.privatePEM
	s.tokens, s.profile, s.certificate, s.liteCertificate = attempt.tokens, attempt.profile, attempt.certificate, attempt.liteCertificate
	s.state, s.verifier, s.redirect, s.started = "", "", "", time.Time{}
}

// redirectAttempt consumes and checks the pending transaction and returns a
// temporary session, with a new key, to complete it on.
func (s *Session) redirectAttempt(callback RedirectCallback) (*Session, error) {
	if s.Pending == nil {
		return nil, errors.New("Browser pending sign-in storage is unavailable")
	}
	if !validPendingSecret(callback.Pending) {
		return nil, errors.New("Invalid pending sign-in; start sign-in again")
	}
	raw, err := s.Pending.Take(callback.Pending)
	if err != nil {
		return nil, fmt.Errorf("Could not resume pending sign-in: %w", err)
	}
	defer clear(raw)
	if len(raw) == 0 {
		return nil, errors.New("Pending sign-in is missing or already used; start sign-in again")
	}
	var pending redirectTransaction
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	defer func() { clear(pending.Seed) }()
	if len(raw) > MaxRedirectRecord || decoder.Decode(&pending) != nil || decoder.Decode(new(any)) != io.EOF || pending.Version != 1 || !validPendingSecret(pending.Verifier) || !validPendingSecret(pending.State) || pending.Seed != nil && len(pending.Seed) != 32 {
		return nil, errors.New("Invalid pending sign-in record; start sign-in again")
	}
	if err := s.settings().Validate(); err != nil {
		return nil, err
	}
	if pending.Settings != s.settings() || pending.RequireHostedMCPPolicy != s.RequireHostedMCPPolicy {
		return nil, errors.New("Sign-in settings changed; start sign-in again")
	}
	now := time.Now()
	if pending.Started.IsZero() || pending.Started.After(now) || !now.Before(pending.Started.Add(RedirectLifetime)) {
		return nil, errors.New("Pending sign-in expired or has an invalid start time; start sign-in again")
	}
	if !validRedirect(pending.Redirect) || callback.Redirect != pending.Redirect {
		return nil, errors.New("Sign-in callback changed; start sign-in again")
	}
	if subtle.ConstantTimeCompare([]byte(callback.State), []byte(pending.State)) != 1 {
		return nil, errors.New("Login state mismatch; start sign-in again")
	}
	// OAuth error responses may omit iss. If supplied, it must still match;
	// successful code responses always require the expected trusted realm.
	if (callback.Error == "" || callback.Issuer != "") && (!s.orgIssuer(callback.Issuer) || pending.Issuer != "" && pending.Issuer != callback.Issuer) {
		return nil, errors.New("Authentication issuer changed; start sign-in again")
	}
	if callback.Error != "" {
		// Retain the protocol cause without reflecting arbitrary callback text,
		// descriptions, credentials or control characters through the bridge.
		if !validOAuthError(callback.Error) {
			return nil, errors.New("Invalid OAuth error code; start sign-in again")
		}
		return nil, fmt.Errorf("Authentication failed: %s", callback.Error)
	}
	if callback.Code == "" {
		return nil, errors.New("No authorization code received")
	}
	// Complete on a temporary session: a failed attempt must not replace an
	// existing sign-in or leave private PKCE/key material on the live Session.
	attempt := &Session{Settings: s.Settings, Client: s.Client, Store: s.Store, RequireHostedMCPPolicy: s.RequireHostedMCPPolicy,
		verifier: pending.Verifier, redirect: pending.Redirect}
	// The key prepared at begin, else a new one as before.
	if pending.Seed != nil {
		err = attempt.useSeed(pending.Seed)
	} else {
		err = attempt.generateKey()
	}
	if err != nil {
		return nil, err
	}
	return attempt, nil
}

// CancelRedirect removes only this attempt, including when it has expired.
func (s *Session) CancelRedirect(handle string) error {
	if s.Pending == nil {
		return errors.New("Browser pending sign-in storage is unavailable")
	}
	if !validPendingSecret(handle) {
		return errors.New("Invalid pending sign-in")
	}
	return s.Pending.Delete(handle)
}

func validOAuthError(code string) bool {
	if len(code) == 0 || len(code) > 128 {
		return false
	}
	for _, c := range code {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}
