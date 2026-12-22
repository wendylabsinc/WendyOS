package cloudaccess

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// AuthHoldingCertificate finds the stored session the dial took cert from: the
// same certificate, or failing that (another process renewed it meanwhile) the
// session for the same tenant.
func AuthHoldingCertificate(cfg *config.Config, cert config.CertificateInfo) *config.AuthConfig {
	var sameTenant *config.AuthConfig
	tenant := cert.TenantUUID()
	for i := range cfg.Auth {
		auth := &cfg.Auth[i]
		if len(auth.Certificates) == 0 {
			continue
		}
		if auth.Certificates[0].PemCertificate == cert.PemCertificate {
			return auth
		}
		if sameTenant == nil && tenant != "" && auth.Certificates[0].TenantUUID() == tenant {
			sameTenant = auth
		}
	}
	return sameTenant
}

// CertificateNotAfter reports the expiration time of the leaf certificate.
func CertificateNotAfter(c config.CertificateInfo) (time.Time, bool) {
	leaves, _ := certs.ParseCertsFromPEM([]byte(c.PemCertificate))
	if len(leaves) == 0 {
		return time.Time{}, false
	}
	return leaves[0].NotAfter, true
}

// RenewExpiredLogin reloads the session under the auth refresh lock, verifies
// it still belongs to the requested tenant and renews its operator certificate
// if necessary. The session is saved even if refresh fails after token rotation.
// The refresh callback must not acquire the lock itself.
func RenewExpiredLogin(ctx context.Context, account, tenant string, refresh func(context.Context, *config.AuthConfig) error) error {
	unlock, err := AcquireAuthRefreshLock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	auth, ok := cfg.ContextByName(account)
	if !ok || len(auth.Certificates) == 0 || auth.Certificates[0].TenantUUID() != tenant {
		return fmt.Errorf("auth context %q no longer holds this login", account)
	}
	auth.InvalidateCachedSecrets()
	if notAfter, ok := CertificateNotAfter(auth.Certificates[0]); ok && time.Now().Before(notAfter) {
		return nil // another process renewed it while this one waited for the lock
	}
	if auth.OAuthIssuer == "" || auth.ServiceAccount != "" {
		return errors.New("this login has no refresh token to renew it with")
	}
	err = refresh(ctx, auth)
	if saveErr := PersistOAuthSession(auth); err == nil {
		err = saveErr
	}
	return err
}

// RenewConnectionLogin renews the expired login that issued cert. A change
// of current context never redirects renewal to a different tenant. The
// refresh callback runs under the auth refresh lock, as in RenewExpiredLogin.
func RenewConnectionLogin(ctx context.Context, cert config.CertificateInfo, refresh func(context.Context, *config.AuthConfig) error) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	auth := AuthHoldingCertificate(cfg, cert)
	if auth == nil {
		return errors.New("no stored login holds this connection's certificate")
	}

	return RenewExpiredLogin(ctx, auth.Name, auth.Certificates[0].TenantUUID(), refresh)
}
