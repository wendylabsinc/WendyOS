// Package browserlogin runs Wendy Cloud's interactive OIDC authorization,
// operator enrollment, and session persistence for CLI, MCP, and native apps.
package browserlogin

import (
	"context"
	"crypto"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/operatormesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrykey"
	"github.com/wendylabsinc/wendy/go/internal/shared/timeproof"
)

// Timeout limits the wait for the browser redirect.
const Timeout = 5 * time.Minute

// ErrTimeout reports that the browser did not finish in time.
var ErrTimeout = errors.New("sign-in timed out before the browser returned")

// MissingOption names an omitted login setting so callers can direct users
// to a matching command flag or deployment setting.
type MissingOption string

func (o MissingOption) Error() string { return string(o) + " is required for OIDC login" }

// Defaults provides a universal browser flow without consulting service
// account environment variables or changing any saved account.
func Defaults(development bool) Options {
	opts := Options{
		ClientID:          DefaultLoginClientID,
		IdentityResource:  DefaultPKIIdentityResource,
		AuthorizationBase: DefaultProdAuthBase,
		CloudResource:     DefaultProdCloudResource,
		IdentityEndpoint:  DefaultProdPKIIdentityEndpoint,
		CloudURL:          DefaultProdCloudDashboard,
		CloudGRPC:         DefaultProdCloudGRPC,
	}
	if development {
		opts.AuthorizationBase = DefaultDevAuthBase
		opts.CloudResource = DefaultDevCloudResource
		opts.IdentityEndpoint = DefaultDevPKIIdentityEndpoint
		opts.CloudURL = DefaultDevCloudDashboard
		opts.CloudGRPC = DefaultDevCloudGRPC
	}
	return opts
}

// Selection identifies a saved sign-in without disclosing credentials.
// The host chooses when to retire its live session and select this account.
type Selection struct {
	Context, Organization string
}

func (s *Selection) capture(cfg *config.Config, added config.AuthConfig) {
	for i := range cfg.Auth {
		saved := &cfg.Auth[i]
		if cloudaccess.SameOAuthSession(saved, &added) {
			s.Context = saved.Name
			if len(saved.Certificates) > 0 {
				s.Organization = saved.Certificates[0].TenantUUID()
			}
			return
		}
	}
}

func Native(ctx context.Context, development bool, openURL func(string)) (Selection, error) {
	if openURL == nil {
		return Selection{}, errors.New("browser sign-in needs a URL handler")
	}
	var saved Selection
	if err := Run(ctx, Defaults(development), Hooks{Authorize: openURL, Saving: saved.capture}); err != nil {
		return Selection{}, err
	}
	return saved, nil
}

// Interactive leaves the current context alone on subsequent desktop logins.
func Interactive(ctx context.Context, development bool, openURL func(string)) error {
	_, err := Native(ctx, development, openURL)
	return err
}

// Hooks leaves presentation and selection policy with the caller.
// Authorize receives the browser URL once the loopback listener is ready.
// SelectLogin selects the account just saved by Run. Use it as a Saving hook
// to resolve the account's final context name inside the same config update.
func SelectLogin(cfg *config.Config, added config.AuthConfig) {
	for i := range cfg.Auth {
		if cloudaccess.SameOAuthSession(&cfg.Auth[i], &added) {
			cfg.CurrentContext = cfg.Auth[i].Name
			return
		}
	}
}

// Hooks leaves presentation and selection policy with the caller.
// Authorize receives the browser URL once the loopback listener is ready.
// Saving runs inside config.Update and must not load or save the profile.
// Progress callbacks are optional. A registry failure is retried on renewal.
type Hooks struct {
	Authorize     func(url string)
	Saving        func(*config.Config, config.AuthConfig)
	Timeout       time.Duration
	KeyGenerated  func(thumbprint string)
	Verified      func()
	Claims        func(verified map[string]any, hasRefreshToken bool)
	Enrolling     func()
	RegistryError func(error)
	SignedIn      func(realm string, key crypto.PublicKey)
}

// oidcCallbackResult carries what the redirect handler observed.
type oidcCallbackResult struct {
	Code  string
	State string
	// Iss is the RFC 9207 issuer identifier the authorization response carried,
	// naming the realm that actually issued the code. It differs from the
	// requested realm when the browser org picker (wendy-auth) switched realms.
	// Empty when the server did not send it.
	Iss string
	Err error
}

// Run creates and saves a refreshable Cloud API session.
//
// The DPoP key is generated once the realm (or the universal start) is settled
// and before the browser opens, because wendy-auth binds the access and
// refresh-token family to its thumbprint.
func Run(ctx context.Context, opts Options, hooks Hooks) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if hooks.Timeout <= 0 {
		hooks.Timeout = Timeout
	}
	if opts.Issuer == "" && opts.AuthorizationBase == "" {
		return fmt.Errorf("an OIDC issuer or authorization base is required")
	}
	if opts.ClientID == "" {
		return MissingOption("client-id")
	}
	if opts.CloudResource == "" {
		return MissingOption("resource")
	}
	if opts.IdentityResource == "" {
		return MissingOption("pki-resource")
	}
	if opts.IdentityEndpoint == "" {
		return MissingOption("pki-identity-endpoint")
	}
	if opts.CloudGRPC == "" {
		return MissingOption("cloud-grpc")
	}
	cloudResource := opts.CloudResource
	identityResource := opts.IdentityResource

	// Step 1: explicit realms use discovery immediately. Realm-less login starts
	// only at the configured authority's fixed global endpoint; discovery waits
	// until the callback identifies the selected realm.
	var meta *cloudaccess.OIDCProviderMetadata
	var err error
	if opts.Issuer != "" {
		issuer, err := validateRealmIssuer(opts.Issuer, opts.Issuer)
		if err != nil {
			return fmt.Errorf("realm issuer %q is not a canonical non-system realm issuer", opts.Issuer)
		}
		opts.Issuer = issuer
		meta, err = cloudaccess.DiscoverOIDC(ctx, opts.Issuer)
		if err != nil {
			return err
		}
	} else {
		opts.AuthorizationBase, err = canonicalAuthorizationBase(opts.AuthorizationBase)
		if err != nil {
			return err
		}
		meta = &cloudaccess.OIDCProviderMetadata{AuthorizationEndpoint: opts.AuthorizationBase + "/authorize"}
	}

	// Step 2: the key, once the authorization target is settled.
	privateKeyPEM, err := certs.GenerateMLDSAKeyPair()
	if err != nil {
		return fmt.Errorf("generating operator key: %w", err)
	}
	key, err := certs.ParseSigningPrivateKeyPEM([]byte(privateKeyPEM))
	if err != nil {
		return fmt.Errorf("parsing generated key: %w", err)
	}
	thumbprint, err := cloudaccess.OperatorJWKThumbprint(key)
	if err != nil {
		return fmt.Errorf("computing key thumbprint: %w", err)
	}
	if hooks.KeyGenerated != nil {
		hooks.KeyGenerated(thumbprint)
	}

	// Step 3: loopback listener for the redirect.
	listener, redirectURI, err := startLoopbackListener()
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()

	verifier, challenge, err := newPKCEVerifier()
	if err != nil {
		return err
	}
	state, err := cloudaccess.RandomURLSafe(16)
	if err != nil {
		return fmt.Errorf("generating state: %w", err)
	}
	nonce, err := cloudaccess.RandomURLSafe(16)
	if err != nil {
		return fmt.Errorf("generating nonce: %w", err)
	}

	authority := opts.Issuer
	if authority == "" {
		authority = opts.AuthorizationBase
	}
	resultCh := make(chan oidcCallbackResult, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", oidcCallbackHandler(state, signedInURL(authority), resultCh))

	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if serveErr := server.Serve(listener); serveErr != nil && serveErr != http.ErrServerClosed {
			resultCh <- oidcCallbackResult{Err: fmt.Errorf("callback server: %w", serveErr)}
		}
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	// Step 4: send the operator to the realm's authorize endpoint.
	if err := ctx.Err(); err != nil {
		return err
	}
	authURL, err := buildAuthorizeURL(meta, opts.ClientID, redirectURI, challenge, state, nonce, identityResource, opts.LoginHint)
	if err != nil {
		return err
	}
	if hooks.Authorize != nil {
		hooks.Authorize(authURL)
	}

	// Step 5: wait for the redirect.
	var result oidcCallbackResult
	select {
	case result = <-resultCh:
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(hooks.Timeout):
		return ErrTimeout
	}
	if result.Err != nil {
		return result.Err
	}

	// Step 5b: honour the RFC 9207 issuer. When the browser org picker switches
	// realms, the callback names the realm that issued the code; the code must be
	// exchanged at THAT realm's token endpoint, and the resulting context's org
	// is derived from the token it returns — never from the realm we requested.
	effectiveIssuer, err := effectiveLoginIssuer(opts.Issuer, opts.AuthorizationBase, result.Iss)
	if err != nil {
		return err
	}
	if opts.Issuer == "" || effectiveIssuer != strings.TrimSuffix(opts.Issuer, "/") {
		// A realm-less start or browser realm switch discovers only after the
		// callback issuer passed the authority and canonical-path checks.
		meta, err = cloudaccess.DiscoverOIDC(ctx, effectiveIssuer)
		if err != nil {
			return err
		}
	}

	// Step 6: exchange the code, DPoP-bound to the key from step 1.
	identityToken, err := exchangeCodeForToken(ctx, key, meta, opts.ClientID, result.Code, verifier, redirectURI, identityResource)
	if err != nil {
		return err
	}

	// Step 7: verify both signed OIDC identity and sender-constrained access.
	// The nonce binds the ID token to this browser attempt; the access-token
	// signature makes cnf, audience, issuer, and subject safe to inspect locally.
	tokenVerifier, err := cloudaccess.LoadOIDCTokenVerifier(ctx, meta)
	if err != nil {
		return err
	}
	subject, err := cloudaccess.VerifyIDToken(tokenVerifier, identityToken, opts.ClientID, nonce)
	if err != nil {
		return err
	}
	claims, err := cloudaccess.VerifyAccessToken(tokenVerifier, identityToken.AccessToken, identityResource, thumbprint)
	if err != nil {
		return fmt.Errorf("verifying pki-core identity access token: %w", err)
	}
	if accessSubject, _ := claims["sub"].(string); accessSubject != subject {
		return fmt.Errorf("ID token and access token identify different subjects")
	}
	if hooks.Verified != nil {
		hooks.Verified()
	}

	if opts.IncludeClaims && hooks.Claims != nil {
		hooks.Claims(claims, identityToken.RefreshToken != "")
	}
	if identityToken.RefreshToken == "" {
		return fmt.Errorf("wendy-auth returned no refresh token; cannot obtain a separate Cloud API token after PKI enrollment")
	}

	// Step 8: create a PKCS#10 request with the same key used for DPoP and ask
	// pki-core directly. pki-core enforces the three-way binding between this
	// key, token cnf.jkt, and the proof's embedded JWK.
	if hooks.Enrolling != nil {
		hooks.Enrolling()
	}
	certInfo, err := cloudaccess.RequestPKIIdentityCertificate(
		ctx, opts.IdentityEndpoint, privateKeyPEM, key,
		identityToken.AccessToken, "", subject,
	)
	if err != nil {
		return err
	}

	// Step 9: wendy-auth currently issues one resource audience at a time.
	// Rotate the same sender-constrained refresh-token family from the PKI
	// audience to the Cloud API audience, and persist only this API token.
	cloudToken, err := cloudaccess.RefreshOIDCToken(
		ctx, key, meta, nil, opts.ClientID, identityToken.RefreshToken, cloudResource,
	)
	if err != nil {
		return fmt.Errorf("obtaining Cloud API token after certificate enrollment: %w", err)
	}
	cloudClaims, err := cloudaccess.VerifyAccessToken(tokenVerifier, cloudToken.AccessToken, cloudResource, thumbprint)
	if err != nil {
		return fmt.Errorf("verifying Cloud API access token: %w", err)
	}
	if cloudSubject, _ := cloudClaims["sub"].(string); cloudSubject != subject {
		return fmt.Errorf("Cloud API token identifies a different subject")
	}
	refreshToken := cloudToken.RefreshToken
	if refreshToken == "" {
		refreshToken = identityToken.RefreshToken
	}

	authEntry := config.AuthConfig{
		CloudDashboard: opts.CloudURL,
		CloudGRPC:      opts.CloudGRPC,
		APIKey:         cloudToken.AccessToken,
		OAuthIssuer:    effectiveIssuer,
		OAuthClientID:  opts.ClientID,
		OAuthResource:  cloudResource,
		PKIResource:    identityResource,
		PKIEndpoint:    opts.IdentityEndpoint,
		OAuthExpiresAt: time.Now().Add(time.Duration(cloudToken.ExpiresIn) * time.Second).UTC().Format(time.RFC3339),
		RefreshToken:   refreshToken,
		DPoPPrivateKey: privateKeyPEM,
		Certificates:   []config.CertificateInfo{certInfo},
	}
	// Registering calls Cloud, so it runs on a snapshot outside the config lock.
	prior, err := config.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	registrykey.Keep(prior, &authEntry)
	if err := registrykey.Register(ctx, &authEntry); err != nil && hooks.RegistryError != nil {
		hooks.RegistryError(err)
	}
	if err := saveSession(ctx, authEntry, hooks.Saving); err != nil {
		return err
	}
	// Record the org's display name while the access token is fresh, so
	// pickers and labels show it rather than the tenant UUID.
	directory := accountops.Directory{
		Refresh: cloudaccess.EnsureCloudAccessToken,
		Fresh:   cloudaccess.OAuthAccessTokenFreshFor,
		Legacy:  (accountops.Services{Refresh: cloudaccess.EnsureCloudAccessToken}).LegacyOrganizations,
	}
	directory.Name(ctx, &authEntry)
	if hooks.SignedIn != nil {
		hooks.SignedIn(IssuerRealm(effectiveIssuer), key.Public())
	}
	timeproof.CacheProof(ctx)
	if directory, err := config.ConfigDir(); err == nil {
		discovery, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, _ = operatormesh.LiteIssuers(discovery, directory, authEntry.PKIEndpoint, certInfo)
		cancel()
	}
	return nil
}

// buildAuthorizeURL assembles the authorization request.
func buildAuthorizeURL(meta *cloudaccess.OIDCProviderMetadata, clientID, redirectURI, challenge, state, nonce, resource, loginHint string) (string, error) {
	u, err := url.Parse(meta.AuthorizationEndpoint)
	if err != nil {
		return "", fmt.Errorf("parsing authorization_endpoint: %w", err)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", oidcScopes)
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	if resource != "" {
		// Carried on the authorization request as well as the token request:
		// RFC 8707 allows either, and sending it here lets the server refuse an
		// unknown resource before the user authenticates.
		q.Set("resource", resource)
	}
	if loginHint != "" {
		q.Set("login_hint", loginHint)
	}
	// url.Values.Encode() renders spaces as "+", which is correct only for an
	// application/x-www-form-urlencoded BODY. In a query string "+" is a
	// literal plus, and wendy-auth parses it strictly: `scope=openid+email`
	// arrives as the single unknown scope "openid+email" and the request is
	// rejected with invalid_scope. Percent-encoding is unambiguous in both
	// contexts, so rewrite the separators.
	//
	// Safe as a blanket replacement here: every other parameter is base64url
	// (which uses '-' and '_', never '+'), a loopback URI, or the login_hint
	// email, whose literal '+' Encode already escapes as %2B.
	u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")
	return u.String(), nil
}

// signedInURL is wendy-auth's themed "signed in" page on the session's
// authority. It is built from the validated issuer or authorization base, never
// from the callback request, so the loopback reply cannot redirect elsewhere.
func signedInURL(authority string) string {
	u, err := url.Parse(authority)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host + "/signed-in"
}

// oidcCallbackHandler receives the authorization response on the loopback
// redirect URI and sends the browser on to signedIn.
func oidcCallbackHandler(state, signedIn string, resultCh chan<- oidcCallbackResult) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if errCode := q.Get("error"); errCode != "" {
			desc := q.Get("error_description")
			http.Error(w, "authorization failed: "+errCode, http.StatusBadRequest)
			resultCh <- oidcCallbackResult{Err: fmt.Errorf("authorization failed: %s %s", errCode, desc)}
			return
		}
		code := q.Get("code")
		gotState := q.Get("state")
		if code == "" {
			http.Error(w, "missing code", http.StatusBadRequest)
			resultCh <- oidcCallbackResult{Err: fmt.Errorf("callback received without an authorization code")}
			return
		}
		// Constant-time compare: `state` is a CSRF defence, so treat it like a
		// secret even though a timing leak here is a stretch.
		if subtle.ConstantTimeCompare([]byte(gotState), []byte(state)) != 1 {
			http.Error(w, "state mismatch", http.StatusBadRequest)
			resultCh <- oidcCallbackResult{Err: fmt.Errorf("state mismatch: the callback did not originate from this login attempt")}
			return
		}
		// The themed page lives on wendy-auth; the plain-text body is for
		// callers that do not follow redirects.
		w.Header().Set("Location", signedIn)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusSeeOther)
		_, _ = io.WriteString(w, "Signed in. You can close this tab and return to Wendy.\n")
		resultCh <- oidcCallbackResult{Code: code, State: gotState, Iss: q.Get("iss")}
	}
}

func saveSession(ctx context.Context, authEntry config.AuthConfig, saving func(*config.Config, config.AuthConfig)) error {
	// Join an in-flight renewal before replacing its session. Otherwise its
	// final token write could restore the old credentials after this login.
	unlock, err := cloudaccess.AcquireAuthRefreshLock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := config.Update(func(cfg *config.Config) (bool, error) {
		// Sign-in may have been cancelled or replaced while registering the
		// key or waiting for another writer to release the config lock.
		if err := ctx.Err(); err != nil {
			return false, err
		}
		// Reauthenticating must retain any user-assigned context name.
		for i := range cfg.Auth {
			if cloudaccess.SameOAuthSession(&cfg.Auth[i], &authEntry) {
				authEntry.Name = cfg.Auth[i].Name
				break
			}
		}
		cfg.AddAuth(authEntry)
		// Name the new session as a context; the first login becomes "default"
		// and current. A later login changes the current context only through
		// the saving hook.
		cfg.EnsureContexts()
		if saving != nil {
			saving(cfg, authEntry)
		}
		return true, nil
	}); err != nil {
		return fmt.Errorf("saving OAuth session and certificates: %w", err)
	}
	return nil
}
