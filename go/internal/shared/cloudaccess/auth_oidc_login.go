// Package cloudaccess renews saved Cloud sessions for native and CLI callers.
// It uses the shared config store and never selects an account or launches a browser.
package cloudaccess

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// OAuthAccessTokenFreshFor reports whether the stored access token stays valid
// for longer than d.
func OAuthAccessTokenFreshFor(auth *config.AuthConfig, d time.Duration) bool {
	expiresAt, err := time.Parse(time.RFC3339, auth.OAuthExpiresAt)
	return err == nil && time.Until(expiresAt) > d
}

// EnsureCloudAccessToken serializes token renewal with other processes,
// reloads the selected account, and persists the updated credentials.
func EnsureCloudAccessToken(ctx context.Context, auth *config.AuthConfig) error {
	if auth == nil {
		return errors.New("Cloud session required")
	}
	if OAuthAccessTokenFreshFor(auth, 90*time.Second) {
		return nil
	}
	unlock, err := AcquireAuthRefreshLock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := ReloadOAuthSession(auth); err != nil {
		return err
	}
	if err := RequireAppTunnelOperator(ctx, auth); err != nil {
		return err
	}
	// The process that held the lock may already have consumed our old token.
	if OAuthAccessTokenFreshFor(auth, 90*time.Second) {
		return nil
	}
	if auth.ServiceAccount != "" {
		return RemintServiceAccountSession(ctx, auth)
	}
	refreshToken, err := auth.OAuthRefreshToken()
	if err != nil {
		return fmt.Errorf("loading OAuth refresh token: %w", err)
	}
	if refreshToken == "" {
		return OIDCSignInRefusedError{errors.New("the saved session has no refresh token")}
	}
	keyPEM, err := auth.OAuthDPoPKey()
	if err != nil {
		return fmt.Errorf("loading OAuth DPoP key: %w", err)
	}
	key, err := certs.ParseSigningPrivateKeyPEM([]byte(keyPEM))
	if err != nil {
		return fmt.Errorf("parsing OAuth DPoP key: %w", err)
	}
	meta, err := DiscoverOIDC(ctx, auth.OAuthIssuer)
	if err != nil {
		return err
	}
	token, err := RefreshOIDCToken(ctx, key, meta, auth, auth.OAuthClientID, refreshToken, auth.OAuthResource)
	if err != nil {
		return fmt.Errorf("refreshing OAuth session: %w", err)
	}
	thumbprint, err := OperatorJWKThumbprint(key)
	if err != nil {
		return fmt.Errorf("computing OAuth DPoP thumbprint: %w", err)
	}
	tokenVerifier, err := LoadOIDCTokenVerifier(ctx, meta)
	if err != nil {
		return err
	}
	if _, err := VerifyAccessToken(tokenVerifier, token.AccessToken, auth.OAuthResource, thumbprint); err != nil {
		return fmt.Errorf("verifying refreshed access token: %w", err)
	}
	auth.APIKey = token.AccessToken
	if token.RefreshToken != "" {
		auth.RefreshToken = token.RefreshToken
	}
	auth.OAuthExpiresAt = time.Now().Add(time.Duration(token.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)
	return PersistOAuthSession(auth)
}

// Callers hold auth-refresh.lock first. config.Update then takes config.lock
// only around this load/modify/save, so an unrelated writer cannot restore a
// pre-rotation snapshot. Never acquire the auth lock from an Update callback.
func PersistOAuthSession(auth *config.AuthConfig) error {
	return config.Update(func(cfg *config.Config) (bool, error) {
		for i := range cfg.Auth {
			if SameOAuthSession(&cfg.Auth[i], auth) {
				cfg.Auth[i] = *auth
				return true, nil
			}
		}
		return false, fmt.Errorf("OAuth session is no longer present in config")
	})
}

// AudienceContains reports whether `aud` includes want. RFC 7519 §4.1.3 permits
// either a bare string or an array.
func AudienceContains(aud any, want string) bool {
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
