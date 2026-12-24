package browserauth

import (
	"context"
	"crypto/x509"
	"errors"
	"net/url"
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
	if err != nil || (s.Keys == nil && clockskew.Passed(leaf.NotAfter, time.Now())) {
		return config.AuthConfig{}, "", failure.Wrap(errors.New("operator certificate expired or invalid"), failure.CredentialsExpired, failure.SignIn)
	}
	if err := s.refreshNative(ctx, leaf, false); err != nil {
		return config.AuthConfig{}, "", err
	}
	cfg := s.settings()
	cert := s.certificate
	if s.Keys != nil {
		cert.OpaqueSigner = s.key
	}
	return config.AuthConfig{
		APIKey: s.tokens.Access, OAuthIssuer: s.meta.Issuer, OAuthExpiresAt: s.profile.Expires,
		CloudGRPC: cfg.CloudGRPC, DPoPPrivateKey: s.privatePEM,
		Certificates: []config.CertificateInfo{cert},
	}, s.profile.Tenant, nil
}

// refreshNative reissues a platform-bound leaf with the original operator
// key. Persist spent refresh handles even if verification or PKI fails.
func (s *Session) refreshNative(ctx context.Context, leaf *x509.Certificate, force bool) error {
	if s.Keys != nil && time.Until(leaf.NotAfter) < min(2*time.Hour, leaf.NotAfter.Sub(leaf.NotBefore)/3) {
		cfg := s.settings()
		identity, err := s.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {s.tokens.Refresh}, "resource": {cfg.IdentityResource}})
		if err != nil {
			return err
		}
		s.tokens.Refresh, s.profile.Expires = identity.Refresh, ""
		if err := s.saveLocked(); err != nil {
			return err
		}
		claims, err := s.verifyAccess(ctx, identity.Access, cfg.IdentityResource)
		if err != nil {
			return err
		}
		if claims["sub"] != s.profile.Subject || claims["tenant_uuid"] != s.profile.Tenant {
			return errors.New("renewal changed operator identity")
		}
		cert, err := requestPKIIdentityCertificate(ctx, s.Client, cfg.IdentityEndpoint, "", s.key, identity.Access, s.profile.Tenant, s.profile.Subject)
		if err != nil {
			return err
		}
		_, _, next, err := splitCertificateChainPEM([]byte(cert.PemCertificate))
		if err != nil {
			return err
		}
		if err = clockskew.Window("renewed certificate", next.NotBefore, next.NotAfter, time.Now()); err != nil {
			return err
		}
		s.certificate = cert
		if err = s.saveLocked(); err != nil {
			return err
		}
		force = true
	}
	if force {
		return s.rotateCloudToken(ctx)
	}
	return s.refreshCloudToken(ctx)
}
