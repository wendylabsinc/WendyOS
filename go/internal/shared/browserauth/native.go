package browserauth

import (
	"context"
	"errors"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/clockskew"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
)

// NativeSnapshot renews a due Cloud access token and copies the authenticated
// identity into the verified native dialer. Never pass this record to a UI.
func (s *Session) NativeSnapshot(ctx context.Context) (config.AuthConfig, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return config.AuthConfig{}, "", err
	}
	if s.profile.Tenant == "" || s.tokens.Access == "" || s.certificate.PemCertificate == "" {
		return config.AuthConfig{}, "", failure.Wrap(errors.New("no active session"), failure.AuthenticationRequired, failure.SignIn)
	}
	_, _, leaf, err := splitCertificateChainPEM([]byte(s.certificate.PemCertificate))
	if err != nil || clockskew.Passed(leaf.NotAfter, time.Now()) {
		return config.AuthConfig{}, "", failure.Wrap(errors.New("operator certificate expired or invalid"), failure.CredentialsExpired, failure.SignIn)
	}
	if err := s.refreshCloudToken(ctx); err != nil {
		return config.AuthConfig{}, "", err
	}
	cfg := s.settings()
	return config.AuthConfig{
		APIKey: s.tokens.Access, OAuthIssuer: s.meta.Issuer, OAuthExpiresAt: s.profile.Expires,
		CloudGRPC: cfg.CloudGRPC, DPoPPrivateKey: s.privatePEM,
		Certificates: []config.CertificateInfo{s.certificate},
	}, s.profile.Tenant, nil
}
