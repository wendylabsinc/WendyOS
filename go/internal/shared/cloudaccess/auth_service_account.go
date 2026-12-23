package cloudaccess

import (
	"bytes"
	"context"
	"crypto"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

const jwtBearerGrantType = "urn:ietf:params:oauth:grant-type:jwt-bearer"

// ServiceAccountIdentity identifies a registered key within its issuer's realm.
type ServiceAccountIdentity struct {
	Issuer  string
	Subject string
}

// RegisterServiceAccount spends a one-time enrollment secret to register the
// caller's ML-DSA key. The caller owns key generation and storage and should
// reserve its destination before enrollment. The enrollment token is discarded.
func RegisterServiceAccount(ctx context.Context, signer crypto.Signer, issuer, secret string) (*ServiceAccountIdentity, error) {
	if signer == nil {
		return nil, fmt.Errorf("missing service-account signing key")
	}
	issuer = strings.TrimSuffix(issuer, "/")
	jwk, _, err := OperatorPublicJWK(signer)
	if err != nil {
		return nil, err
	}
	kid, err := OperatorJWKThumbprint(signer)
	if err != nil {
		return nil, err
	}
	enrollURL := issuer + "/service-accounts/enroll"
	pop, err := NewDPoPProof(signer, http.MethodPost, enrollURL, "")
	if err != nil {
		return nil, fmt.Errorf("building enrollment proof: %w", err)
	}
	body, err := json.Marshal(map[string]any{"enrollment_secret": secret, "public_jwk": jwk, "pop": pop})
	if err != nil {
		return nil, err
	}
	token, err := PostForToken(ctx, issuer, enrollURL, "application/json", body)
	if err != nil {
		return nil, fmt.Errorf("enrolling service account: %w", err)
	}
	claims, err := serviceAccountClaims(token, kid, issuer, "")
	if err != nil {
		return nil, err
	}
	subject, _ := claims["sub"].(string)
	if subject == "" {
		return nil, fmt.Errorf("enrollment access token carries no sub claim")
	}
	return &ServiceAccountIdentity{Issuer: issuer, Subject: subject}, nil
}

// MintServiceAccountToken exchanges a fresh assertion for an access token at
// the realm's token endpoint. The assertion signature is the proof of
// possession, so the request carries no DPoP proof; wendy-auth binds the token
// to the registered key named by kid.
func MintServiceAccountToken(ctx context.Context, key crypto.Signer, issuer, subject, resource string) (*OIDCTokenResponse, error) {
	issuer = strings.TrimSuffix(issuer, "/")
	meta, err := DiscoverOIDC(ctx, issuer)
	if err != nil {
		return nil, err
	}
	_, alg, err := OperatorPublicJWK(key)
	if err != nil {
		return nil, err
	}
	kid, err := OperatorJWKThumbprint(key)
	if err != nil {
		return nil, err
	}
	jti, err := RandomURLSafe(16)
	if err != nil {
		return nil, fmt.Errorf("generating assertion jti: %w", err)
	}
	now := time.Now()
	assertion, err := cloudrequest.SignJWS(key,
		map[string]any{"alg": alg, "kid": kid},
		map[string]any{
			"iss": subject, "sub": subject, "aud": meta.TokenEndpoint, "jti": jti,
			"iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
		})
	if err != nil {
		return nil, fmt.Errorf("signing service-account assertion: %w", err)
	}
	form := url.Values{}
	form.Set("grant_type", jwtBearerGrantType)
	form.Set("assertion", assertion)
	if resource != "" {
		form.Set("resource", resource)
	}
	token, err := PostForToken(ctx, issuer, meta.TokenEndpoint, "application/x-www-form-urlencoded", []byte(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("minting service-account token: %w", err)
	}
	if _, err := serviceAccountClaims(token, kid, issuer, resource); err != nil {
		return nil, err
	}
	return token, nil
}

func PostForToken(ctx context.Context, issuer, endpoint, contentType string, body []byte) (*OIDCTokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := oidcHTTPClient(issuer, endpoint).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	return parseTokenResponse(resp)
}

// serviceAccountClaims refuses a token not bound to our key, from another
// realm, or for another audience, before it is stored.
func serviceAccountClaims(token *OIDCTokenResponse, kid, issuer, resource string) (map[string]any, error) {
	claims, err := DecodeJWTClaims(token.AccessToken)
	if err != nil {
		return nil, fmt.Errorf("inspecting service-account access token: %w", err)
	}
	if ConfirmationThumbprint(claims) != kid {
		return nil, fmt.Errorf("service-account access token is not bound to this key")
	}
	if iss, _ := claims["iss"].(string); iss != issuer {
		return nil, fmt.Errorf("service-account access token issuer %q does not match %q", iss, issuer)
	}
	if resource != "" && !AudienceContains(claims["aud"], resource) {
		return nil, fmt.Errorf("service-account access token audience does not include %s", resource)
	}
	return claims, nil
}

func TokenExpiry(token *OIDCTokenResponse) string {
	return time.Now().Add(time.Duration(token.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)
}

// RemintServiceAccountSession replaces the session's access token with a newly
// minted one and persists it. Callers hold the auth refresh lock.
func RemintServiceAccountSession(ctx context.Context, auth *config.AuthConfig) error {
	keyPEM, err := auth.OAuthDPoPKey()
	if err != nil {
		return fmt.Errorf("loading service-account key: %w", err)
	}
	signer, err := certs.ParseSigningPrivateKeyPEM([]byte(keyPEM))
	if err != nil {
		return fmt.Errorf("parsing service-account key: %w", err)
	}
	token, err := MintServiceAccountToken(ctx, signer, auth.OAuthIssuer, auth.ServiceAccount, auth.OAuthResource)
	if err != nil {
		return err
	}
	auth.APIKey = token.AccessToken
	auth.OAuthExpiresAt = TokenExpiry(token)
	return PersistOAuthSession(auth)
}
