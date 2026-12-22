package browserlogin

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
)

const DefaultLoginClientID = "wendy-cli"
const DefaultProdAuthBase = "https://auth.wendy.dev"
const DefaultProdCloudDashboard = "https://cloud.wendy.dev"
const DefaultProdCloudGRPC = "api.wendy.dev:443"
const DefaultProdCloudResource = "https://cloud.wendy.dev/api"
const DefaultProdPKIIdentityEndpoint = "https://identity.pki.wendy.dev/v1/identity/certificate"
const DefaultDevAuthBase = "https://auth.dev.wendy.sh"
const DefaultDevCloudDashboard = "https://cloud.dev.wendy.sh"
const DefaultDevCloudGRPC = "api.dev.wendy.sh:443"
const DefaultDevCloudResource = "https://cloud.dev.wendy.sh/api"
const DefaultPKIIdentityResource = cloudaccess.DefaultPKIIdentityResource
const DefaultDevPKIIdentityEndpoint = cloudaccess.DefaultDevPKIIdentityEndpoint

// OpenID Connect login against wendy-auth for the Wendy Cloud API and
// pki-core. The native client uses authorization code + PKCE and binds both
// resource tokens and the operator CSR to one local DPoP key.

// oidcScopes: `groups` is read once at session establishment and drives cloud's
// live authorization decisions. The realm must advertise it.
const oidcScopes = "openid email profile groups"

// Options configures a single login attempt.
type Options struct {
	// Issuer is an explicitly selected realm issuer URL. When it is empty,
	// AuthorizationBase starts the realm-less universal browser flow and the
	// exact realm issuer must arrive in the RFC 9207 callback.
	Issuer            string
	AuthorizationBase string
	// LoginHint prefills the email on the universal page (OIDC login_hint)
	// when email discovery found no pinned realm.
	LoginHint string
	// ClientID is the public client registered in that realm. Public + PKCE,
	// token_endpoint_auth_method=none: public clients cannot keep a secret.
	ClientID string
	// CloudResource is the audience used for the access token persisted for
	// ordinary Cloud API calls. IdentityResource is the pki-core audience used
	// only during certificate bootstrap.
	CloudResource    string
	IdentityResource string
	// IdentityEndpoint is pki-core's operator-identity CSR endpoint. Its exact
	// canonical URL is bound into the resource-request DPoP proof.
	IdentityEndpoint string
	// CloudURL and CloudGRPC identify the API environment this session targets.
	CloudURL  string
	CloudGRPC string
	// IncludeClaims permits delivery of verified claims to the Claims hook.
	IncludeClaims bool
}

// IssuerRealm returns a short realm label for display.
func IssuerRealm(issuer string) string {
	u, err := url.Parse(issuer)
	if err != nil {
		return issuer
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := range parts {
		if parts[i] == "realms" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return issuer
}

// effectiveLoginIssuer selects and validates the exact realm that may receive
// the authorization code. Realm-less starts require RFC 9207 `iss`; an explicit
// realm retains the compatibility fallback for servers that omit it.
func effectiveLoginIssuer(requested, authorizationBase, callbackIss string) (string, error) {
	requested = strings.TrimSuffix(requested, "/")
	authority := requested
	if authority == "" {
		authority = strings.TrimSuffix(authorizationBase, "/")
		if callbackIss == "" {
			return "", fmt.Errorf("realm-less authorization response did not identify its issuer; refusing to exchange the code")
		}
	}
	if callbackIss == "" {
		return validateRealmIssuer(requested, requested)
	}
	return validateRealmIssuer(authority, callbackIss)
}

func validateRealmIssuer(authority, issuer string) (string, error) {
	issuer = strings.TrimSuffix(issuer, "/")
	if !cloudaccess.SameIssuerOrigin(issuer, authority) {
		return "", fmt.Errorf("callback issuer mismatch: %q is not on the configured authority %q; refusing to exchange the code", issuer, authority)
	}
	u, err := url.Parse(issuer)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("callback issuer mismatch: %q is not a canonical realm issuer", issuer)
	}
	parts := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
	if len(parts) != 2 || parts[0] != "realms" || parts[1] == "" || parts[1] == "system" {
		return "", fmt.Errorf("callback issuer mismatch: %q is not a canonical non-system realm issuer", issuer)
	}
	if decoded, err := url.PathUnescape(parts[1]); err != nil || decoded != parts[1] || strings.Contains(decoded, "/") {
		return "", fmt.Errorf("callback issuer mismatch: %q contains an invalid realm", issuer)
	}
	return issuer, nil
}

func canonicalAuthorizationBase(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSuffix(raw, "/"))
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("invalid wendy-auth authorization base %q", raw)
	}
	loopback := u.Hostname() == "localhost"
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		loopback = ip.IsLoopback()
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return "", fmt.Errorf("invalid wendy-auth authorization base %q: want HTTPS or loopback HTTP", raw)
	}
	return u.String(), nil
}

// newPKCEVerifier returns a high-entropy code_verifier and its S256 challenge.
func newPKCEVerifier() (verifier, challenge string, err error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("generating PKCE verifier: %w", err)
	}
	verifier = cloudaccess.Base64URL(raw)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, cloudaccess.Base64URL(sum[:]), nil
}

const (
	oidcCallbackAddr = "127.0.0.1:8765"
	RedirectURI      = "http://127.0.0.1:8765/callback"
)

// startLoopbackListener binds the static OIDC callback port and returns its
// registered redirect URI.
//
// Loopback rather than the device-code grant: wendy-auth does not advertise
// urn:ietf:params:oauth:grant-type:device_code, and the existing
// `wendy auth login` already uses a loopback callback, so this keeps one shape.
func startLoopbackListener() (net.Listener, string, error) {
	listener, err := net.Listen("tcp", oidcCallbackAddr)
	if err != nil {
		return nil, "", fmt.Errorf("binding OIDC callback server to %s: %w", oidcCallbackAddr, err)
	}
	return listener, RedirectURI, nil
}

// exchangeCodeForToken performs the authorization_code exchange with a DPoP
// proof and the RFC 8707 resource indicator.
//
// If the server answers `use_dpop_nonce`, the proof is rebuilt once with the
// supplied nonce and retried — RFC 9449 §8 requires clients to handle this, and
// wendy-auth can be configured to demand it
// (WENDY_AUTH_DPOP_REQUIRE_NONCE).
func exchangeCodeForToken(
	ctx context.Context,
	key crypto.Signer,
	meta *cloudaccess.OIDCProviderMetadata,
	clientID, code, verifier, redirectURI, resource string,
) (*cloudaccess.OIDCTokenResponse, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", clientID)
	form.Set("code_verifier", verifier)
	if resource != "" {
		form.Set("resource", resource)
	}
	return cloudaccess.ExchangeDPoPToken(ctx, key, meta.Issuer, meta.TokenEndpoint, form)
}
