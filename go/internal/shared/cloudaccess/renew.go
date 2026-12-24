package cloudaccess

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// AuthHoldingCertificate accepts a rotated certificate only with a captured
// login binding. Older callers need a unique, exact certificate match.
func AuthHoldingCertificate(cfg *config.Config, cert config.CertificateInfo) *config.AuthConfig {
	if cert.LoginIdentity != nil {
		return storedLogin(cfg, *cert.LoginIdentity)
	}
	var match *config.AuthConfig
	for i := range cfg.Auth {
		auth := &cfg.Auth[i]
		if cert.PemCertificate == "" || len(auth.Certificates) == 0 || auth.Certificates[0].PemCertificate != cert.PemCertificate {
			continue
		}
		if match != nil {
			return nil
		}
		match = auth
	}
	return match
}

func storedLogin(cfg *config.Config, id config.LoginIdentity) *config.AuthConfig {
	auth, ok := cfg.ContextByName(id.Name)
	if !ok || len(auth.Certificates) == 0 || *auth.ConnectionCertificate().LoginIdentity != id {
		return nil
	}
	return auth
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
// the original login identity and renews its operator certificate
// if necessary. The session is saved even if refresh fails after token rotation.
// The refresh callback must not acquire the lock itself.
func RenewExpiredLogin(ctx context.Context, id config.LoginIdentity, refresh func(context.Context, *config.AuthConfig) error) error {
	unlock, err := AcquireAuthRefreshLock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	auth := storedLogin(cfg, id)
	if auth == nil {
		return fmt.Errorf("auth context %q no longer holds this login", id.Name)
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
	if cert.LoginIdentity != nil {
		return RenewExpiredLogin(ctx, *cert.LoginIdentity, refresh)
	}
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	auth := AuthHoldingCertificate(cfg, cert)
	if auth == nil {
		return errors.New("no stored login holds this connection's certificate")
	}

	return RenewExpiredLogin(ctx, *auth.ConnectionCertificate().LoginIdentity, refresh)
}
