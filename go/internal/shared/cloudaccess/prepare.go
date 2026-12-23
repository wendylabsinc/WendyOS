package cloudaccess

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/clockskew"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// Prepare the selected session before discovery or dialing. Shared by the
// auth picker, Cloud selectors and direct-device connection recovery.
// X.509 renewal remains first; sign-in re-issuance is current-context only.
func PrepareCertificate(ctx context.Context, auth *config.AuthConfig, ensureFreshCertificateFn, reissueCurrentCertificate func(context.Context, *config.AuthConfig) error, warn func(error)) error {
	if auth == nil || len(auth.Certificates) == 0 {
		return nil
	}
	// Renewal saves the whole config, even for non-OAuth sessions. Serialize
	// it with token rotation and reload before using or persisting credentials.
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
	if len(auth.Certificates) == 0 {
		return nil
	}
	// A future held leaf is a clock problem, not issuance authority. Refuse
	// before either renewal path can spend. Malformed leaves are diagnosed
	// by the connection as before.
	if auth.OAuthIssuer != "" {
		if leaf, parseErr := certs.ParseStoredLeaf(auth.Certificates[0].PemCertificate); parseErr == nil {
			if err := clockskew.NotBefore("operator certificate", leaf.NotBefore, TimeNowFn()); err != nil {
				return fmt.Errorf("%w; check this computer's clock", err)
			}
		}
	}
	previous := auth.Certificates[0].PemCertificate
	err = ensureFreshCertificateFn(ctx, auth)
	if len(auth.Certificates) == 0 {
		return err
	}
	// Preserve successful X.509 renewal, even if PKI deliberately returns a
	// short lifetime. Never immediately follow it with another issuance.
	if auth.Certificates[0].PemCertificate != previous {
		return err
	}
	notAfter, expiryErr := LeafNotAfterFn(auth.Certificates[0].PemCertificate)
	if expiryErr != nil {
		return err
	}
	now := TimeNowFn()
	if !CertNeedsRenewal(notAfter, now, CertificateRenewalMargin(auth.Certificates[0].PemCertificate)) {
		return err
	}
	if auth.OAuthIssuer != "" && auth.ServiceAccount == "" {
		err = reissueCurrentCertificate(ctx, auth)
		var persistence CertificatePersistenceError
		if err == nil || IsOIDCSignInRefused(err) || errors.As(err, &persistence) || ctx.Err() != nil {
			return err
		}
	}
	if TimeNowFn().Before(notAfter) {
		if err != nil && warn != nil {
			warn(err)
		}
		return nil
	}
	if err == nil {
		err = ErrCertExpired
	}
	return err
}

// PrepareDefaultCloudCertificate refreshes a selected native session without
// printing warnings, registering CLI credentials or sharing reissue budgets
// across different operations and accounts.
func PrepareDefaultCloudCertificate(ctx context.Context, auth *config.AuthConfig) error {
	var budget ReissueBudget
	err := PrepareCertificate(ctx, auth, EnsureFreshCertificate, func(ctx context.Context, a *config.AuthConfig) error {
		return budget.Reissue(ctx, a, func(ctx context.Context, a *config.AuthConfig) error { return RefreshOIDCCertificate(ctx, a, false) })
	}, nil)
	if err != nil && (IsOIDCSignInRefused(err) || strings.Contains(err.Error(), "wendy auth ")) {
		return nativeLoginError{err}
	}
	return err
}

// Preserve error classification for the host while keeping terminal commands
// out of the sign-in message shown in a native application.
type nativeLoginError struct{ cause error }

func (nativeLoginError) Error() string {
	return "Cloud credentials need attention. Select the intended account and sign in again."
}
func (e nativeLoginError) Unwrap() error { return e.cause }
