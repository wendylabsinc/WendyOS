package commands

// The interactive wendy-auth browser round-trip, token persistence, and refresh
// path. The discovery, PKCE, JWK thumbprint, and DPoP primitives live in
// auth_oidc.go.

import (
	"bytes"
	"context"
	"crypto"
	"crypto/subtle"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/cli/operatormesh"
	clitimesync "github.com/wendylabsinc/wendy/go/internal/cli/timesync"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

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

// performOIDCLogin creates and saves a refreshable Cloud API session for the
// person at the terminal, printing each step.
func performOIDCLogin(ctx context.Context, opts oidcLoginOptions) error {
	authorize := showOIDCLoginURL
	if openURL, ok := ctx.Value(desktopLoginURLKey{}).(func(string)); ok && openURL != nil {
		authorize = openURL
	}
	return runOIDCLogin(ctx, opts, oidcLoginHooks{
		say:       func(line string) { fmt.Println(line) },
		authorize: authorize,
	})
}

// showOIDCLoginURL opens the sign-in URL in the browser, or prints it alone on
// its line when no one is at the terminal.
func showOIDCLoginURL(authURL string) {
	if !humanPresent() {
		printLoginURLForManualOpen(authURL)
		return
	}
	fmt.Println(tui.InfoMessage("Opening your browser to sign in..."))
	fmt.Println("  " + authURL)
	if openErr := openBrowser(authURL); openErr != nil {
		fmt.Println(tui.WarningMessage("Could not open a browser automatically; open the URL above manually."))
	}
}

// oidcLoginHooks is how runOIDCLogin reports progress. performOIDCLogin prints
// each step; beginOIDCLogin, whose caller's stdout may carry the MCP protocol,
// prints nothing. Each hook may be nil.
type oidcLoginHooks struct {
	// say receives each status line.
	say func(line string)
	// authorize receives the sign-in URL once the callback listener is up.
	authorize func(authURL string)
	// saving may adjust the config the new session is saved into.
	saving func(cfg *config.Config, added config.AuthConfig)
}

func (h oidcLoginHooks) print(line string) {
	if h.say != nil {
		h.say(line)
	}
}

// runOIDCLogin creates and saves a refreshable Cloud API session.
//
// The DPoP key is generated once the realm (or the universal start) is settled
// and before the browser opens, because wendy-auth binds the access and
// refresh-token family to its thumbprint.
func runOIDCLogin(ctx context.Context, opts oidcLoginOptions, hooks oidcLoginHooks) error {
	if opts.Issuer == "" && opts.AuthorizationBase == "" {
		return fmt.Errorf("an OIDC issuer or authorization base is required")
	}
	if opts.ClientID == "" {
		return fmt.Errorf("--client-id is required")
	}
	if opts.CloudResource == "" {
		return fmt.Errorf("--resource is required for OIDC login")
	}
	if opts.IdentityResource == "" {
		return fmt.Errorf("--pki-resource is required for OIDC login")
	}
	if opts.IdentityEndpoint == "" {
		return fmt.Errorf("--pki-identity-endpoint is required for OIDC login")
	}
	if opts.CloudGRPC == "" {
		return fmt.Errorf("--cloud-grpc is required for OIDC login")
	}
	cloudResource := opts.CloudResource
	identityResource := opts.IdentityResource

	// Step 1: explicit realms use discovery immediately. Realm-less login starts
	// only at the configured authority's fixed global endpoint; discovery waits
	// until the callback identifies the selected realm.
	var meta *oidcProviderMetadata
	var err error
	if opts.Issuer != "" {
		issuer, err := validateRealmIssuer(opts.Issuer, opts.Issuer)
		if err != nil {
			return fmt.Errorf("realm issuer %q is not a canonical non-system realm issuer", opts.Issuer)
		}
		opts.Issuer = issuer
		meta, err = discoverOIDC(ctx, opts.Issuer)
		if err != nil {
			return err
		}
	} else {
		opts.AuthorizationBase, err = canonicalAuthorizationBase(opts.AuthorizationBase)
		if err != nil {
			return err
		}
		meta = &oidcProviderMetadata{AuthorizationEndpoint: opts.AuthorizationBase + "/authorize"}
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
	thumbprint, err := operatorJWKThumbprint(key)
	if err != nil {
		return fmt.Errorf("computing key thumbprint: %w", err)
	}
	hooks.print(tui.SuccessMessage(fmt.Sprintf("Generated operator key (jkt %s).", thumbprint)))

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
	state, err := randomURLSafe(16)
	if err != nil {
		return fmt.Errorf("generating state: %w", err)
	}
	nonce, err := randomURLSafe(16)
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
	authURL, err := buildAuthorizeURL(meta, opts.ClientID, redirectURI, challenge, state, nonce, identityResource, opts.LoginHint)
	if err != nil {
		return err
	}
	if hooks.authorize != nil {
		hooks.authorize(authURL)
	}

	// Step 5: wait for the redirect.
	var result oidcCallbackResult
	select {
	case result = <-resultCh:
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(browserLoginTimeout):
		return browserLoginTimeoutError()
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
		meta, err = discoverOIDC(ctx, effectiveIssuer)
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
	tokenVerifier, err := loadOIDCTokenVerifier(ctx, meta)
	if err != nil {
		return err
	}
	subject, err := verifyIDToken(tokenVerifier, identityToken, opts.ClientID, nonce)
	if err != nil {
		return err
	}
	claims, err := verifyAccessToken(tokenVerifier, identityToken.AccessToken, identityResource, thumbprint)
	if err != nil {
		return fmt.Errorf("verifying pki-core identity access token: %w", err)
	}
	if accessSubject, _ := claims["sub"].(string); accessSubject != subject {
		return fmt.Errorf("ID token and access token identify different subjects")
	}
	hooks.print(tui.SuccessMessage("Access token signature and sender constraint verified."))

	if opts.PrintClaims {
		printClaims(claims, identityToken)
	}
	if identityToken.RefreshToken == "" {
		return fmt.Errorf("wendy-auth returned no refresh token; cannot obtain a separate Cloud API token after PKI enrollment")
	}

	// Step 8: create a PKCS#10 request with the same key used for DPoP and ask
	// pki-core directly. pki-core enforces the three-way binding between this
	// key, token cnf.jkt, and the proof's embedded JWK.
	hooks.print(tui.InfoMessage("Requesting an operator certificate from pki-core..."))
	certInfo, err := requestPKIIdentityCertificate(
		ctx, opts.IdentityEndpoint, privateKeyPEM, key,
		identityToken.AccessToken, "", subject,
	)
	if err != nil {
		return err
	}

	// Step 9: wendy-auth currently issues one resource audience at a time.
	// Rotate the same sender-constrained refresh-token family from the PKI
	// audience to the Cloud API audience, and persist only this API token.
	cloudToken, err := refreshOIDCToken(
		ctx, key, meta, nil, opts.ClientID, identityToken.RefreshToken, cloudResource,
	)
	if err != nil {
		return fmt.Errorf("obtaining Cloud API token after certificate enrollment: %w", err)
	}
	cloudClaims, err := verifyAccessToken(tokenVerifier, cloudToken.AccessToken, cloudResource, thumbprint)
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
	keepRegistryKey(prior, &authEntry)
	registerRegistryKeyAfterMint(ctx, &authEntry)
	// Update, not Load then Save: auth_login runs this inside the long-lived
	// MCP server, which may persist a refreshed token while the browser is open.
	if err := config.Update(func(cfg *config.Config) (bool, error) {
		cfg.AddAuth(authEntry)
		// Name the new session as a context; the first login becomes "default"
		// and current. A later login changes the current context only through
		// the saving hook.
		cfg.EnsureContexts()
		if hooks.saving != nil {
			hooks.saving(cfg, authEntry)
		}
		return true, nil
	}); err != nil {
		return fmt.Errorf("saving OAuth session and certificates: %w", err)
	}
	// Record the org's display name while the access token is fresh, so
	// pickers and labels show it rather than the tenant UUID.
	cloudOrganizationName(ctx, &authEntry)
	hooks.print(tui.SuccessMessage(fmt.Sprintf("Signed in to %s. API session and certificates saved.", issuerRealm(effectiveIssuer))))
	hooks.print(sessionKeyLine(keyAlgorithmName(key.Public()), "OIDC"))
	clitimesync.CacheProof(ctx)
	if directory, err := config.ConfigDir(); err == nil {
		discovery, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, _ = operatormesh.LiteIssuers(discovery, directory, authEntry.PKIEndpoint, certInfo)
		cancel()
	}
	return nil
}

// keepRegistryKey keeps this machine's registry key across sign-ins of the
// same operator on the same session; another principal starts without one.
func keepRegistryKey(cfg *config.Config, entry *config.AuthConfig) {
	for _, prior := range cfg.Auth {
		if sameOAuthSession(&prior, entry) && len(prior.Certificates) > 0 && prior.Certificates[0].PrincipalURI == entry.Certificates[0].PrincipalURI {
			entry.RegistryPrivateKey, entry.RegistryKeyID = prior.RegistryPrivateKey, prior.RegistryKeyID
		}
	}
}

// requestPKIIdentityCertificate implements pki-core's operator identity wire
// contract: raw PKCS#10 body, DPoP authorization, and a leaf-first PEM chain.
// privateKeyPEM is the CSR key; key signs the DPoP proof. They differ only for
// the Lite leaf (P-256 CSR proved by the ML-DSA session). The call always goes
// through cloudrequest.HTTPClient, so sign-in and refresh both send an id.
func requestPKIIdentityCertificate(
	ctx context.Context,
	endpoint, privateKeyPEM string,
	key crypto.Signer,
	accessToken, expectedTenant, subject string,
) (config.CertificateInfo, error) {
	if accessToken == "" {
		return config.CertificateInfo{}, fmt.Errorf("requesting pki-core identity certificate: access token is empty")
	}
	htu, err := canonicalHTU(endpoint)
	if err != nil {
		return config.CertificateInfo{}, err
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return config.CertificateInfo{}, fmt.Errorf("invalid pki-core identity endpoint %q", endpoint)
	}
	loopback := u.Hostname() == "localhost"
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		loopback = ip.IsLoopback()
	}
	if (u.Scheme != "https" && !(u.Scheme == "http" && loopback)) ||
		u.User != nil || u.Fragment != "" || u.Path != "/v1/identity/certificate" {
		return config.CertificateInfo{}, fmt.Errorf("invalid pki-core identity endpoint %q: want HTTPS (or loopback HTTP) with path /v1/identity/certificate", endpoint)
	}
	csrPEM, err := certs.GenerateCSR([]byte(privateKeyPEM), subject, nil)
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("generating operator CSR: %w", err)
	}
	proof, err := newDPoPAccessProof(key, http.MethodPost, htu, accessToken)
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("building pki-core DPoP proof: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(csrPEM))
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("building pki-core identity request: %w", err)
	}
	req.Header.Set("Authorization", "DPoP "+accessToken)
	req.Header.Set("DPoP", proof)
	req.Header.Set("Content-Type", "application/pkcs10")
	req.Header.Set("Accept", "application/pem-certificate-chain")

	resp, err := cloudrequest.HTTPClient.Do(req)
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("calling pki-core identity endpoint %s: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if readErr != nil {
		return config.CertificateInfo{}, fmt.Errorf("reading pki-core identity response: %w", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		detail := strings.TrimSpace(string(body))
		if resp.StatusCode == http.StatusUnauthorized {
			detail = "unauthorized (verify the realm-to-tenant mapping and PKI audience)"
		}
		return config.CertificateInfo{}, cloudrequest.Correlate(resp, fmt.Errorf("pki-core identity endpoint returned %d: %s", resp.StatusCode, detail))
	}
	if len(body) > 1<<20 {
		return config.CertificateInfo{}, fmt.Errorf("pki-core identity response exceeds 1 MiB")
	}
	leafPEM, chainPEM, leaf, err := splitCertificateChainPEM(body)
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("parsing pki-core certificate chain: %w", err)
	}
	csrKey, err := certs.ParseSigningPrivateKeyPEM([]byte(privateKeyPEM))
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("parsing operator CSR key: %w", err)
	}
	wantPublicKey, err := x509.MarshalPKIXPublicKey(csrKey.Public())
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("encoding generated operator public key: %w", err)
	}
	gotPublicKey, err := x509.MarshalPKIXPublicKey(leaf.PublicKey)
	if err != nil || !bytes.Equal(gotPublicKey, wantPublicKey) {
		return config.CertificateInfo{}, fmt.Errorf("pki-core returned a certificate for a different key")
	}
	principalURI, ok := certs.TenantPrincipalFromCert(leaf)
	if !ok {
		return config.CertificateInfo{}, fmt.Errorf("pki-core certificate must contain exactly one tenant SPIFFE principal")
	}
	identity, err := certs.ParsePrincipal(principalURI)
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("parsing pki-core certificate principal: %w", err)
	}
	operatorPrefix := fmt.Sprintf("spiffe://wendy.sh/tenant/%s/operator/", identity.TenantUUID)
	if !strings.HasPrefix(principalURI, operatorPrefix) || identity.EntityID != subject {
		return config.CertificateInfo{}, fmt.Errorf("pki-core returned a certificate for a different operator")
	}
	if expectedTenant != "" && identity.TenantUUID != expectedTenant {
		return config.CertificateInfo{}, fmt.Errorf("pki-core returned tenant %q while renewing tenant %q", identity.TenantUUID, expectedTenant)
	}
	// Apply the same small issuance skew on initial sign-in and re-issue.
	// Never extend expiry or accept an inverted validity interval.
	now := timeNowFn()
	if !now.Before(leaf.NotAfter) || !leaf.NotBefore.Before(leaf.NotAfter) {
		return config.CertificateInfo{}, fmt.Errorf("pki-core returned an expired or invalid certificate validity interval")
	}
	if leaf.NotBefore.After(now.Add(certificateIssuanceSkew)) {
		return config.CertificateInfo{}, fmt.Errorf("pki-core certificate is not yet valid; check this computer's clock")
	}
	return config.CertificateInfo{
		PemCertificate:      leafPEM,
		PemCertificateChain: chainPEM,
		PemPrivateKey:       privateKeyPEM,
		PrincipalURI:        principalURI,
	}, nil
}

func splitCertificateChainPEM(chain []byte) (string, string, *x509.Certificate, error) {
	rest := chain
	var encoded [][]byte
	var leaf *x509.Certificate
	for len(bytes.TrimSpace(rest)) > 0 {
		block, remaining := pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" {
			return "", "", nil, fmt.Errorf("response contains non-certificate PEM data")
		}
		if leaf == nil {
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return "", "", nil, err
			}
			leaf = cert
		}
		encoded = append(encoded, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: block.Bytes}))
		rest = remaining
	}
	if leaf == nil {
		return "", "", nil, fmt.Errorf("response contains no certificate")
	}
	return string(encoded[0]), string(bytes.Join(encoded[1:], nil)), leaf, nil
}

// Indirect so renewal tests can model a token crossing its freshness margin
// during the best-effort network proof fetch.
var cacheOIDCCertificateTimeProofFn = clitimesync.CacheProof

// refreshOIDCCertificate replays the direct pki-core flow for an existing
// OAuth session. A still-fresh independent Cloud API token is preserved;
// an expired one is refreshed before returning to callers holding the lock.
// The DPoP key cannot change here:
// pki-core requires it to remain the CSR key as well. With lite set it issues
// the session's P-256 Lite leaf instead of the primary: same token and DPoP
// key, a fresh P-256 CSR key. Callers hold the auth-refresh lock throughout;
// each rotated handle is saved before further validation or issuance.
func refreshOIDCCertificate(ctx context.Context, auth *config.AuthConfig, lite bool) error {
	if len(auth.Certificates) == 0 || auth.Certificates[0].TenantUUID() == "" {
		return fmt.Errorf("stored OAuth session has no authoritative tenant certificate")
	}
	expectedTenant := auth.Certificates[0].TenantUUID()
	heldPrincipal, err := certs.ParsePrincipal(auth.Certificates[0].CertificatePrincipal())
	if err != nil {
		return fmt.Errorf("reading stored operator identity: %w", err)
	}
	refreshToken, err := auth.OAuthRefreshToken()
	if err != nil {
		return fmt.Errorf("loading OAuth refresh token: %w", err)
	}
	if refreshToken == "" {
		return oidcSignInRefusedError{errors.New("the saved session has no refresh token")}
	}
	privateKeyPEM, err := auth.OAuthDPoPKey()
	if err != nil {
		return fmt.Errorf("loading OAuth DPoP key: %w", err)
	}
	key, err := certs.ParseSigningPrivateKeyPEM([]byte(privateKeyPEM))
	if err != nil {
		return fmt.Errorf("parsing OAuth DPoP key: %w", err)
	}
	thumbprint, err := operatorJWKThumbprint(key)
	if err != nil {
		return fmt.Errorf("computing OAuth DPoP thumbprint: %w", err)
	}
	meta, err := discoverOIDC(ctx, auth.OAuthIssuer)
	if err != nil {
		return err
	}
	identityResource := auth.PKIResource
	if identityResource == "" {
		identityResource = defaultPKIIdentityResource
	}
	identityEndpoint := auth.PKIEndpoint
	if identityEndpoint == "" {
		identityEndpoint = defaultDevPKIIdentityEndpoint
	}

	identityToken, err := refreshOIDCToken(
		ctx, key, meta, auth, auth.OAuthClientID, refreshToken, identityResource,
	)
	if err != nil {
		return fmt.Errorf("obtaining pki-core identity token: %w", err)
	}
	if identityToken.RefreshToken == "" {
		return fmt.Errorf("wendy-auth did not rotate the refresh token for pki-core enrollment")
	}
	// The old handle is consumed. Checkpoint its successor before any more
	// network work so interruption cannot leave only the spent handle on disk.
	if err := persistRotatedOAuthToken(auth, identityToken.RefreshToken); err != nil {
		return err
	}
	tokenVerifier, err := loadOIDCTokenVerifier(ctx, meta)
	if err != nil {
		return err
	}
	claims, err := verifyAccessToken(tokenVerifier, identityToken.AccessToken, identityResource, thumbprint)
	if err != nil {
		return fmt.Errorf("verifying pki-core identity token: %w", err)
	}
	subject, _ := claims["sub"].(string)
	if subject == "" {
		return fmt.Errorf("pki-core identity token carries no sub claim")
	}
	if subject != heldPrincipal.EntityID {
		return fmt.Errorf("pki-core identity token identifies a different operator")
	}

	csrKeyPEM := privateKeyPEM
	if lite {
		if csrKeyPEM, err = certs.GenerateKeyPair(); err != nil {
			return err
		}
	}
	certInfo, err := requestPKIIdentityCertificate(
		ctx, identityEndpoint, csrKeyPEM, key,
		identityToken.AccessToken, expectedTenant, subject,
	)
	if err != nil {
		return err
	}
	if lite {
		if err := checkLiteOperatorLeaf(certInfo.PemCertificate); err != nil {
			return err
		}
	}
	if !lite {
		leaf, err := certs.ParseStoredLeaf(certInfo.PemCertificate)
		if err != nil {
			return err
		}
		margin := certificateRenewalMargin(certInfo.PemCertificate)
		if leaf.NotAfter.Sub(timeNowFn()) <= margin {
			return fmt.Errorf("The replacement certificate is already inside its %s renewal margin. Try again later.", margin)
		}
	}
	// Issuing a certificate does not invalidate a still-fresh Cloud token.
	// Only rotate again when Cloud calls (including key registration below)
	// need a fresh token; those calls must not re-enter the held auth lock.
	if !oauthAccessTokenFreshFor(auth, 90*time.Second) {
		cloudToken, err := refreshOIDCToken(
			ctx, key, meta, auth, auth.OAuthClientID, identityToken.RefreshToken, auth.OAuthResource,
		)
		if err != nil {
			return fmt.Errorf("restoring Cloud API token after certificate refresh: %w", err)
		}
		if cloudToken.RefreshToken != "" {
			if err := persistRotatedOAuthToken(auth, cloudToken.RefreshToken); err != nil {
				return err
			}
		}
		cloudClaims, err := verifyAccessToken(tokenVerifier, cloudToken.AccessToken, auth.OAuthResource, thumbprint)
		if err != nil {
			return fmt.Errorf("verifying refreshed Cloud API token: %w", err)
		}
		if cloudSubject, _ := cloudClaims["sub"].(string); cloudSubject != subject {
			return fmt.Errorf("refreshed Cloud API token identifies a different subject")
		}
		auth.APIKey = cloudToken.AccessToken
		auth.OAuthExpiresAt = time.Now().Add(time.Duration(cloudToken.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)
	}
	auth.PKIResource = identityResource
	auth.PKIEndpoint = identityEndpoint
	if lite {
		auth.LiteCertificate = certInfo.PemCertificate + certInfo.PemCertificateChain
		auth.LitePrivateKey = csrKeyPEM
	} else {
		auth.Certificates = []config.CertificateInfo{certInfo}
	}
	cacheOIDCCertificateTimeProofFn(ctx)
	return nil
}

// The caller holds the auth-refresh lock. A failed checkpoint is fatal even
// when an older certificate is usable: this handle has already rotated.
func persistRotatedOAuthToken(auth *config.AuthConfig, token string) error {
	auth.RefreshToken = token
	if err := persistOAuthSession(auth); err != nil {
		return certificatePersistenceError{err}
	}
	return nil
}

// oauthAccessTokenFreshFor reports whether the stored access token stays valid
// for longer than d.
func oauthAccessTokenFreshFor(auth *config.AuthConfig, d time.Duration) bool {
	expiresAt, err := time.Parse(time.RFC3339, auth.OAuthExpiresAt)
	return err == nil && time.Until(expiresAt) > d
}

func ensureOAuthAccessToken(ctx context.Context, auth *config.AuthConfig) error {
	if oauthAccessTokenFreshFor(auth, 90*time.Second) {
		return nil
	}
	unlock, err := acquireAuthRefreshLock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := reloadOAuthSession(auth); err != nil {
		return err
	}
	if err := requireAppTunnelOperator(ctx, auth); err != nil {
		return err
	}
	// The process that held the lock may already have consumed our old token.
	if oauthAccessTokenFreshFor(auth, 90*time.Second) {
		return nil
	}
	if auth.ServiceAccount != "" {
		return remintServiceAccountSession(ctx, auth)
	}
	refreshToken, err := auth.OAuthRefreshToken()
	if err != nil {
		return fmt.Errorf("loading OAuth refresh token: %w", err)
	}
	if refreshToken == "" {
		return oidcSignInRefusedError{errors.New("the saved session has no refresh token")}
	}
	keyPEM, err := auth.OAuthDPoPKey()
	if err != nil {
		return fmt.Errorf("loading OAuth DPoP key: %w", err)
	}
	key, err := certs.ParseSigningPrivateKeyPEM([]byte(keyPEM))
	if err != nil {
		return fmt.Errorf("parsing OAuth DPoP key: %w", err)
	}
	meta, err := discoverOIDC(ctx, auth.OAuthIssuer)
	if err != nil {
		return err
	}
	token, err := refreshOIDCToken(ctx, key, meta, auth, auth.OAuthClientID, refreshToken, auth.OAuthResource)
	if err != nil {
		return fmt.Errorf("refreshing OAuth session: %w", err)
	}
	// Rotation consumes the old handle even if verification subsequently
	// fails (for example while fetching JWKS). Preserve the successor first.
	if token.RefreshToken != "" {
		if err := persistRotatedOAuthToken(auth, token.RefreshToken); err != nil {
			return err
		}
	}
	thumbprint, err := operatorJWKThumbprint(key)
	if err != nil {
		return fmt.Errorf("computing OAuth DPoP thumbprint: %w", err)
	}
	tokenVerifier, err := loadOIDCTokenVerifier(ctx, meta)
	if err != nil {
		return err
	}
	if _, err := verifyAccessToken(tokenVerifier, token.AccessToken, auth.OAuthResource, thumbprint); err != nil {
		return fmt.Errorf("verifying refreshed access token: %w", err)
	}
	auth.APIKey = token.AccessToken
	if token.RefreshToken != "" {
		auth.RefreshToken = token.RefreshToken
	}
	auth.OAuthExpiresAt = time.Now().Add(time.Duration(token.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)
	return persistOAuthSession(auth)
}

// Callers hold auth-refresh.lock first. config.Update then takes config.lock
// only around this load/modify/save, so an unrelated writer cannot restore a
// pre-rotation snapshot. Never acquire the auth lock from an Update callback.
func persistOAuthSession(auth *config.AuthConfig) error {
	return config.Update(func(cfg *config.Config) (bool, error) {
		for i := range cfg.Auth {
			if sameOAuthSession(&cfg.Auth[i], auth) {
				cfg.Auth[i] = *auth
				return true, nil
			}
		}
		return false, fmt.Errorf("OAuth session is no longer present in config")
	})
}

// buildAuthorizeURL assembles the authorization request.
func buildAuthorizeURL(meta *oidcProviderMetadata, clientID, redirectURI, challenge, state, nonce, resource, loginHint string) (string, error) {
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

// audienceContains reports whether `aud` includes want. RFC 7519 §4.1.3 permits
// either a bare string or an array.
func audienceContains(aud any, want string) bool {
	switch v := aud.(type) {
	case string:
		return v == want
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

func printClaims(claims map[string]any, token *oidcTokenResponse) {
	fmt.Println()
	fmt.Println("Access token claims:")
	for _, k := range []string{"iss", "sub", "org_id", "tenant_uuid", "aud", "scope", "exp"} {
		v, ok := claims[k]
		if !ok {
			continue
		}
		// encoding/json decodes every JSON number as float64, so a numeric date
		// like exp prints as 1.785860416e+09 under %v. Render whole numbers as
		// integers, and expiries as a human-readable time as well.
		if f, isNum := v.(float64); isNum && f == math.Trunc(f) {
			if k == "exp" || k == "iat" || k == "nbf" {
				ts := time.Unix(int64(f), 0)
				fmt.Printf("  %-12s %d  (%s, in %s)\n", k, int64(f),
					ts.Format(time.RFC3339), time.Until(ts).Round(time.Second))
				continue
			}
			fmt.Printf("  %-12s %d\n", k, int64(f))
			continue
		}
		fmt.Printf("  %-12s %v\n", k, v)
	}
	if _, ok := claims["tenant_uuid"]; !ok {
		// Cloud uses this claim to map the wendy-auth realm to an organization.
		fmt.Println(tui.WarningMessage(
			"  no tenant_uuid claim — this realm is not linked to a Cloud organization."))
	}
	if token.RefreshToken != "" {
		fmt.Printf("  %-12s (present)\n", "refresh")
	}
	fmt.Println()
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
		_, _ = io.WriteString(w, "Signed in. You can close this tab and return to the terminal.\n")
		resultCh <- oidcCallbackResult{Code: code, State: gotState, Iss: q.Get("iss")}
	}
}
