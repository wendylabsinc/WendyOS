package cloudaccess

import (
	"context"
	"crypto"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/savedaccount"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// OIDCProviderMetadata is the subset of OIDC discovery this flow needs.
type OIDCProviderMetadata struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	JWKSURI               string   `json:"jwks_uri"`
	CodeChallengeMethods  []string `json:"code_challenge_methods_supported"`
	GrantTypes            []string `json:"grant_types_supported"`
	ScopesSupported       []string `json:"scopes_supported"`
	RequirePAR            bool     `json:"require_pushed_authorization_requests"`
}

// OIDCTokenResponse is the token endpoint's success payload.
type OIDCTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	IDToken      string `json:"id_token"`
}

// oidcHTTPClient sends the correlation id only to the issuer's own host: its
// discovery document may name a token or JWKS endpoint anywhere.
func oidcHTTPClient(issuer, endpoint string) *http.Client {
	if SameIssuerOrigin(endpoint, issuer) {
		return cloudrequest.HTTPClient
	}
	return http.DefaultClient
}

// SameIssuerOrigin reports whether two issuer URLs share scheme and host, i.e.
// name realms on the same wendy-auth deployment. The RFC 9207 issuer on an
// authorization response may switch realms (path) but must never move the code
// exchange to a different host — that would hand the authorization code to an
// unrelated issuer (the mix-up attack the check defends against).
func SameIssuerOrigin(a, b string) bool {
	ua, erra := url.Parse(a)
	ub, errb := url.Parse(b)
	if erra != nil || errb != nil || ua.Scheme == "" || ua.Host == "" {
		return false
	}
	return ua.Scheme == ub.Scheme && ua.Host == ub.Host
}

// DiscoverOIDC fetches the realm's OIDC metadata.
//
// It deliberately checks that the advertised issuer matches the one requested:
// a discovery document that names a different issuer is either a
// misconfiguration or an attempt to redirect the client to another realm, and
// every downstream check (token `iss`, JWKS location) keys off this value.
func DiscoverOIDC(ctx context.Context, issuer string) (*OIDCProviderMetadata, error) {
	issuer = strings.TrimSuffix(issuer, "/")
	discoveryURL := issuer + "/.well-known/openid-configuration"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, discoveryURL, nil)
	if err != nil {
		return nil, fmt.Errorf("building discovery request: %w", err)
	}
	resp, err := cloudrequest.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching %s: %w", discoveryURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, cloudrequest.Correlate(resp, fmt.Errorf("discovery at %s returned %d: %s", discoveryURL, resp.StatusCode, strings.TrimSpace(string(body))))
	}

	var meta OIDCProviderMetadata
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
		return nil, fmt.Errorf("decoding discovery document: %w", err)
	}
	if meta.Issuer != issuer {
		return nil, fmt.Errorf("discovery issuer mismatch: requested %q, document declares %q", issuer, meta.Issuer)
	}
	if meta.AuthorizationEndpoint == "" || meta.TokenEndpoint == "" {
		return nil, fmt.Errorf("discovery document missing authorization_endpoint or token_endpoint")
	}
	if meta.RequirePAR {
		return nil, fmt.Errorf("issuer requires pushed authorization requests, which the realm-less flow does not support")
	}
	// PKCE S256 is mandatory on this authorization server; fail loudly rather
	// than silently downgrading to a flow it will reject anyway.
	if len(meta.CodeChallengeMethods) > 0 && !oidcContainsString(meta.CodeChallengeMethods, "S256") {
		return nil, fmt.Errorf("realm does not advertise PKCE S256 (got %v)", meta.CodeChallengeMethods)
	}
	return &meta, nil
}

// Base64URL encodes without padding, as every JOSE/OAuth structure requires.
func Base64URL(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// RandomURLSafe returns n bytes of entropy, base64url-encoded. Used for `state`
// and DPoP `jti`.
func RandomURLSafe(n int) (string, error) {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return Base64URL(raw), nil
}

func OperatorPublicJWK(signer crypto.Signer) (map[string]string, string, error) {
	return cloudrequest.OperatorPublicJWK(signer)
}

func OperatorJWKThumbprint(signer crypto.Signer) (string, error) {
	return cloudrequest.OperatorJWKThumbprint(signer)
}

func NewDPoPProof(key crypto.Signer, htm, htu, nonce string) (string, error) {
	return cloudrequest.NewDPoPProof(key, htm, htu, nonce)
}

func CanonicalHTU(raw string) (string, error) {
	return cloudrequest.CanonicalHTU(raw)
}

// DecodeJWTClaims returns the decoded payload of a JWS compact token.
//
// This does NOT verify the signature: it exists so the CLI can inspect what it
// received and assert the cnf.jkt binding locally. Cloud verifies the token
// signature, issuer, and audience before authorizing an API request.
func DecodeJWTClaims(token string) (map[string]any, error) {
	return savedaccount.UnverifiedClaims(token)
}

// ConfirmationThumbprint extracts cnf.jkt from decoded claims, if present.
func ConfirmationThumbprint(claims map[string]any) string {
	cnf, ok := claims["cnf"].(map[string]any)
	if !ok {
		return ""
	}
	jkt, _ := cnf["jkt"].(string)
	return jkt
}

func oidcContainsString(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// ErrInvalidGrant marks Auth's invalid_grant. For a refresh token it is final:
// a refused refresh token never becomes valid again.
var ErrInvalidGrant = errors.New("invalid_grant")

const (
	refreshRetryMin = time.Second
	refreshRetryMax = 5 * time.Minute
)

// RefreshGate remembers, per token endpoint and refresh token, what this
// process learned from Auth: a refusal (never present the token again) or that
// Auth is busy (429, 5xx: wait as asked before presenting it again). Transport
// errors are not gated: the next call, often a user's command, tries at once.
// ponytail: entries for refused tokens are never removed; a process sees few.
var RefreshGate = struct {
	sync.Mutex
	Refused map[string]error
	Retry   map[string]refreshRetry
}{Refused: map[string]error{}, Retry: map[string]refreshRetry{}}

type refreshRetry struct {
	At    time.Time
	delay time.Duration
	err   error
}

// RefreshOIDCToken is the only place the CLI presents a refresh token. saved is
// the stored session the token came from (nil during login); the caller holds
// the auth-refresh lock. When Auth refuses the token with invalid_grant it is
// removed from saved and persisted, so no process presents it again, and the
// error tells the user to sign in again.
func RefreshOIDCToken(
	ctx context.Context,
	key crypto.Signer,
	meta *OIDCProviderMetadata,
	saved *config.AuthConfig,
	clientID, refreshToken, resource string,
) (*OIDCTokenResponse, error) {
	gateKey := meta.TokenEndpoint + " " + refreshToken
	RefreshGate.Lock()
	refused, isRefused := RefreshGate.Refused[gateKey]
	retry, waiting := RefreshGate.Retry[gateKey]
	RefreshGate.Unlock()
	if isRefused {
		return nil, refused
	}
	if waiting && time.Now().Before(retry.At) {
		return nil, fmt.Errorf("%w (next attempt in %s)", retry.err, time.Until(retry.At).Round(time.Second))
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", clientID)
	form.Set("refresh_token", refreshToken)
	if resource != "" {
		form.Set("resource", resource)
	}
	token, err := ExchangeDPoPToken(ctx, key, meta.Issuer, meta.TokenEndpoint, form)

	RefreshGate.Lock()
	defer RefreshGate.Unlock()
	delete(RefreshGate.Retry, gateKey)
	switch {
	case err == nil:
	case errors.Is(err, ErrInvalidGrant):
		if !IsOIDCSignInRefused(err) {
			err = OIDCSignInRefusedError{err}
		}
		RefreshGate.Refused[gateKey] = err
		if saved != nil {
			if saveErr := forgetRefusedRefreshToken(saved, refreshToken); saveErr != nil {
				err = errors.Join(err, fmt.Errorf("removing the refused sign-in: %w", saveErr))
			}
		}
	default:
		var busy oidcTokenBusyError
		if !errors.As(err, &busy) {
			break
		}
		retry.delay = min(max(2*retry.delay, refreshRetryMin), refreshRetryMax)
		if busy.retryAfter > 0 {
			retry.delay = min(busy.retryAfter, refreshRetryMax)
		}
		RefreshGate.Retry[gateKey] = refreshRetry{time.Now().Add(retry.delay), retry.delay, err}
	}
	return token, err
}

// forgetRefusedRefreshToken removes a refused refresh token from the saved
// session, and only that: a login that saved a newer session meanwhile (without
// the auth-refresh lock) keeps its token and every other field.
func forgetRefusedRefreshToken(saved *config.AuthConfig, refused string) error {
	if current, _ := saved.OAuthRefreshToken(); current == refused {
		saved.RefreshToken = ""
	}
	return config.Update(func(cfg *config.Config) (bool, error) {
		for i := range cfg.Auth {
			entry := &cfg.Auth[i]
			if !SameOAuthSession(entry, saved) {
				continue
			}
			// Another process may have stored a new token under the same reference.
			entry.InvalidateCachedSecrets()
			if stored, err := entry.OAuthRefreshToken(); err != nil || stored != refused {
				return false, nil
			}
			entry.RefreshToken = ""
			return true, nil
		}
		return false, nil
	})
}

// oidcTokenBusyError is a 429 or 5xx from the token endpoint: Auth may accept
// the same request later, after retryAfter when it said so.
type oidcTokenBusyError struct {
	error
	retryAfter time.Duration
}

func (e oidcTokenBusyError) Unwrap() error { return e.error }

func retryAfter(h http.Header) time.Duration {
	v := h.Get("Retry-After")
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if at, err := http.ParseTime(v); err == nil {
		return time.Until(at)
	}
	return 0
}

func ExchangeDPoPToken(
	ctx context.Context,
	key crypto.Signer,
	issuer, tokenEndpoint string,
	form url.Values,
) (*OIDCTokenResponse, error) {
	htu, err := CanonicalHTU(tokenEndpoint)
	if err != nil {
		return nil, err
	}

	doRequest := func(nonce string) (*http.Response, error) {
		proof, err := NewDPoPProof(key, http.MethodPost, htu, nonce)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(form.Encode()))
		if err != nil {
			return nil, fmt.Errorf("building token request: %w", err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("DPoP", proof)
		return oidcHTTPClient(issuer, tokenEndpoint).Do(req)
	}

	resp, err := doRequest("")
	if err != nil {
		return nil, fmt.Errorf("calling token endpoint: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusBadRequest {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var oauthErr struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(body, &oauthErr)
		if oauthErr.Error == "use_dpop_nonce" {
			nonce := resp.Header.Get("DPoP-Nonce")
			if nonce == "" {
				return nil, fmt.Errorf("server demanded a DPoP nonce but sent no DPoP-Nonce header")
			}
			_ = resp.Body.Close()
			retry, err := doRequest(nonce)
			if err != nil {
				return nil, fmt.Errorf("retrying token request with nonce: %w", err)
			}
			defer func() { _ = retry.Body.Close() }()
			return parseTokenResponse(retry)
		}
		return nil, cloudrequest.Correlate(resp, OIDCTokenFailure(http.StatusBadRequest, body))
	}

	return parseTokenResponse(resp)
}

func parseTokenResponse(resp *http.Response) (*OIDCTokenResponse, error) {
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		err := OIDCTokenFailure(resp.StatusCode, body)
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			err = oidcTokenBusyError{err, retryAfter(resp.Header)}
		}
		return nil, cloudrequest.Correlate(resp, err)
	}
	var out OIDCTokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decoding token response: %w", err)
	}
	if out.AccessToken == "" {
		return nil, fmt.Errorf("token response contained no access_token")
	}
	return &out, nil
}

// Only Auth's session refusal warrants signing in again. PKI denials,
// discovery failures, rate limits and token configuration errors do not.
func OIDCTokenFailure(status int, body []byte) error {
	var failure struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &failure)
	// Provider descriptions and non-JSON bodies can contain credentials or
	// terminal controls. Report only recognized OAuth error codes.
	detail := ""
	switch failure.Error {
	case "invalid_request", "invalid_client", "invalid_grant", "unauthorized_client",
		"unsupported_grant_type", "invalid_scope", "invalid_target", "invalid_resource",
		"access_denied", "temporarily_unavailable", "server_error", "use_dpop_nonce", "invalid_dpop_proof":
		detail = ": " + failure.Error
	}
	err := fmt.Errorf("token endpoint returned %d%s", status, detail)
	if failure.Error == "invalid_grant" {
		err = fmt.Errorf("token endpoint returned %d: %w", status, ErrInvalidGrant)
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden ||
		(status == http.StatusBadRequest && (failure.Error == "invalid_grant" || failure.Error == "access_denied")) {
		return OIDCSignInRefusedError{err}
	}
	return err
}
