package deviceclient

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/browserauth"
	"github.com/wendylabsinc/wendy/go/internal/shared/clockskew"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
)

// Settings specifies a trusted deployment and registered OAuth client. Never
// source these endpoints from a callback or from untrusted user input.
type Settings = browserauth.Settings

// Profile is safe to display. ProfileWarning includes failures to persist login.
type Profile = browserauth.Profile

// CredentialStore holds one account in protected storage. Save must commit
// synchronously. A missing account loads as nil, nil. Supply a separate store
// for each account and deployment. Implement WrappedKeyStore to wrap the key.
type CredentialStore = browserauth.CredentialStore
type WrappedKeyStore = browserauth.WrappedKeyStore

// ErrStorage indicates a failure of a host-provided credential store.
var ErrStorage = browserauth.ErrStorage

// ErrInvalid identifies invalid client configuration and malformed input.
var ErrInvalid = errors.New("invalid Wendy account input")

// ErrSignIn means the caller should offer interactive authentication.
var ErrSignIn = errors.New("a fresh Wendy login is required")

// Account coordinates one login. Its methods serialize token rotation and
// storage writes. Do not call methods on it from browser or store callbacks.
// Existing device clients are independent snapshots. Close them before logout.
type Account struct {
	keys     SignerProvider
	settings Settings
	store    CredentialStore
	session  *browserauth.Session
	gate     chan struct{}
	pending  *attempt
}

type attempt struct {
	id       string
	session  *browserauth.Session
	redirect string
}

// NewAccount uses the host's browser through SignIn and the host's protected
// credential store. Pass nil for memory-only sign-in. No CLI profile is read.
func NewAccount(settings Settings, store CredentialStore) (*Account, error) {
	if err := settings.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	a := &Account{settings: settings, store: store, gate: make(chan struct{}, 1)}
	a.session = a.fresh()
	return a, nil
}

// SignerProvider supplies concurrency-safe ML-DSA-65 signers whose Public
// method returns *mldsa.PublicKey. Sign signs raw messages with an empty
// context. The reference must contain no exportable key material.
type SignerProvider = browserauth.SignerProvider

// NewOpaqueAccount requires platform-managed keys for new and restored logins.
// Use a dedicated credential slot with a single writer. The provider must
// remain usable until all derived device clients have closed.
func NewOpaqueAccount(settings Settings, store CredentialStore, keys SignerProvider) (*Account, error) {
	if keys == nil {
		return nil, fmt.Errorf("%w: signer provider required", ErrInvalid)
	}
	a, err := NewAccount(settings, store)
	if err != nil {
		return nil, err
	}
	a.keys = keys
	a.session.Keys = keys
	return a, nil
}

func (a *Account) fresh() *browserauth.Session {
	return &browserauth.Session{Native: true, Keys: a.keys, Settings: &a.settings, Store: a.store, Client: &http.Client{
		Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (a *Account) lock(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case a.gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			a.unlock()
			return err
		}
		return nil
	}
}
func (a *Account) unlock() { <-a.gate }

func accountError(err error) error {
	if errors.Is(err, ErrStorage) {
		return err
	}
	if errors.Is(err, browserauth.ErrInvalidCallback) {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	var skew *clockskew.Error
	if failure.Describe(err).Remedy == failure.SignIn || errors.As(err, &skew) && skew.Expired {
		return errors.Join(ErrSignIn, err)
	}
	return err
}

// Begin creates a single-use PKCE request. Open the returned URL in the host
// browser. The callback must be a registered app link at HTTPS /auth/callback.
// Only one request can be outstanding. Call Cancel on dismissal.
func (a *Account) Begin(ctx context.Context, email, redirect string) (string, error) {
	start, _, err := a.begin(ctx, email, redirect, false)
	return start, err
}

// BeginAttempt is Begin with an idempotent cancellation function scoped to
// this browser round trip. Call it if the host dismisses sign-in or drops
// the result. A delayed cancellation will not discard a newer request.
func (a *Account) BeginAttempt(ctx context.Context, email, redirect string) (string, func(), error) {
	start, pending, err := a.begin(ctx, email, redirect, false)
	if err != nil {
		return "", nil, err
	}
	return start, func() { a.cancel(pending.id) }, nil
}

// BeginLogin returns an opaque attempt ID for event-driven hosts to pass
// back with the browser result or dismissal, independently of request IDs.
func (a *Account) BeginLogin(ctx context.Context, email, redirect string) (url, id string, err error) {
	return a.beginLogin(ctx, email, redirect, false)
}

// BeginLoginBeforeUnlock starts a browser attempt with the credential store
// locked. Unlock the store before CompleteLogin. The callback is single-use
// even if storage is unavailable. Platform signers still require prior access.
func (a *Account) BeginLoginBeforeUnlock(ctx context.Context, email, redirect string) (url, id string, err error) {
	return a.beginLogin(ctx, email, redirect, true)
}

func (a *Account) beginLogin(ctx context.Context, email, redirect string, deferUnlock bool) (url, id string, err error) {
	url, pending, err := a.begin(ctx, email, redirect, deferUnlock)
	if err != nil {
		return "", "", err
	}
	return url, pending.id, nil
}

// CancelLogin ignores a delayed dismissal from an earlier browser attempt.
func (a *Account) CancelLogin(id string) {
	if id != "" {
		a.cancel(id)
	}
}

// CompleteLogin consumes the specified attempt even if the browser returned
// an invalid callback. A stale ID cannot consume a newer attempt.
func (a *Account) CompleteLogin(ctx context.Context, id, callback string) (Profile, error) {
	if id == "" {
		return Profile{}, ErrInvalid
	}
	return a.complete(ctx, callback, id)
}

func (a *Account) begin(ctx context.Context, email, redirect string, deferUnlock bool) (string, *attempt, error) {
	if !strings.HasPrefix(redirect, "https://") {
		return "", nil, fmt.Errorf("%w: HTTPS callback required", ErrInvalid)
	}
	if err := a.lock(ctx); err != nil {
		return "", nil, err
	}
	defer a.unlock()
	if a.pending != nil {
		return "", nil, fmt.Errorf("%w: sign-in already pending", ErrInvalid)
	}
	next := &attempt{id: rand.Text(), session: a.fresh(), redirect: redirect}
	next.session.UnlockAfterRedirect = deferUnlock
	start, err := next.session.Begin(ctx, email, "", redirect)
	if err != nil {
		return "", nil, accountError(err)
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	a.pending = next
	return start, next, nil
}

// Cancel discards an outstanding browser request. To interrupt a network call
// already in progress, cancel the context supplied to Begin or Complete.
func (a *Account) Cancel() { a.cancel("") }

func (a *Account) cancel(want string) {
	a.gate <- struct{}{}
	defer a.unlock()
	if want == "" || a.pending != nil && a.pending.id == want {
		a.pending = nil
	}
}

// SignIn presents the authorization URL and waits for the full callback URL.
// The host must stop waiting when ctx is canceled. A failed attempt preserves
// the active login. Use Begin and Complete instead for event-driven apps.
func (a *Account) SignIn(ctx context.Context, email, redirect string, present func(context.Context, string) (string, error)) (Profile, error) {
	if present == nil {
		return Profile{}, fmt.Errorf("%w: browser required", ErrInvalid)
	}
	start, pending, err := a.begin(ctx, email, redirect, false)
	if err != nil {
		return Profile{}, err
	}
	defer a.cancel(pending.id)
	callback, err := present(ctx, start)
	if err != nil {
		return Profile{}, err
	}
	return a.complete(ctx, callback, pending.id)
}

// Complete consumes only a callback for the pending state, even if its
// exchange fails. Cancel on dismissal or a callback without usable state.
func (a *Account) Complete(ctx context.Context, callback string) (Profile, error) {
	return a.complete(ctx, callback, "")
}

func (a *Account) complete(ctx context.Context, callback string, want string) (Profile, error) {
	if err := a.lock(ctx); err != nil {
		return Profile{}, err
	}
	defer a.unlock()
	pending := a.pending
	if pending == nil || want != "" && want != pending.id {
		return Profile{}, context.Canceled
	}
	base, query, ok := strings.Cut(callback, "?")
	q, err := url.ParseQuery(query)
	if err != nil || len(q["state"]) != 1 || !pending.session.MatchesState(q.Get("state")) {
		// An explicit attempt ID already matched under the account lock.
		// Unscoped callbacks need a matching state to identify their owner.
		if want != "" {
			a.pending = nil
		}
		return Profile{}, fmt.Errorf("%w: invalid callback state", ErrInvalid)
	}
	a.pending = nil
	if !ok || base != pending.redirect || strings.Contains(query, "#") {
		return Profile{}, fmt.Errorf("%w: invalid callback destination", ErrInvalid)
	}
	if q.Has("error") || len(q["code"]) != 1 || len(q["iss"]) != 1 {
		return Profile{}, fmt.Errorf("%w: incomplete or rejected sign-in", ErrInvalid)
	}
	profile, err := pending.session.Complete(ctx, q.Get("code"), q.Get("state"), q.Get("iss"))
	if err != nil {
		return Profile{}, accountError(err)
	}
	a.session = pending.session
	return profile, nil
}

// Restore resumes the saved login, renewing an expired access token. A missing
// record requires sign-in. Storage and connectivity errors remain distinct.
func (a *Account) Restore(ctx context.Context) (Profile, error) {
	if err := a.lock(ctx); err != nil {
		return Profile{}, err
	}
	defer a.unlock()
	// Restore validates a temporary session and can invalidate a spent
	// refresh token on the active session even when verification fails.
	p, err := a.session.Restore(ctx)
	if err != nil {
		return Profile{}, accountError(err)
	}
	a.pending = nil
	if p == nil {
		a.session = a.fresh()
		return Profile{}, ErrSignIn
	}
	return *p, nil
}

// Client refreshes a due Cloud token and returns a caller-owned snapshot.
// Obtain a fresh client on reconnect. No interactive prompt is launched.
func (a *Account) Client(ctx context.Context) (*Client, error) {
	if err := a.lock(ctx); err != nil {
		return nil, err
	}
	defer a.unlock()
	auth, tenant, err := a.session.NativeSnapshot(ctx)
	if err != nil {
		return nil, accountError(err)
	}
	return newClientWithIssuer(auth, tenant, a.settings.RelayIssuer)
}

// SignOut attempts refresh-family revocation and clears the local login.
// Use explicit sign-out to clear a damaged record before signing in again.
// Unreadable stores and incompatible signing policies leave the slot intact.
// Storage failures are returned even though the in-memory session is dropped.
func (a *Account) SignOut(ctx context.Context) error {
	if err := a.lock(ctx); err != nil {
		return err
	}
	defer a.unlock()
	a.pending = nil
	err := a.session.SignOut(ctx)
	a.session = a.fresh()
	return err
}
