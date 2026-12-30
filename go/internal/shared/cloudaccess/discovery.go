package cloudaccess

import (
	"context"
	"crypto/sha256"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// Discovery runs repeatedly in a long-lived mobile process. Keep retry state
// across scans and foreground changes, independent of explicit user requests.
var discoveryRetries = make(discoveryFailures)

type discoveryFailure struct {
	credentials [32]byte
	delay       time.Duration
	retryAt     time.Time
	err         error
}

type discoveryFailures map[string]discoveryFailure

func PrepareDiscoveryCertificate(ctx context.Context, auth *config.AuthConfig) error {
	return discoveryRetries.prepare(ctx, auth, func(ctx context.Context, a *config.AuthConfig) error {
		return RefreshOIDCCertificate(ctx, a, false)
	})
}

func discoveryCredentials(a *config.AuthConfig) ([32]byte, error) {
	// Secret-store references may be stable across logins and token rotations.
	token, err := a.OAuthRefreshToken()
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256([]byte(a.Certificates[0].PemCertificate + "\x00" + token)), nil
}

func (failures discoveryFailures) prepare(ctx context.Context, auth *config.AuthConfig, refresh func(context.Context, *config.AuthConfig) error) error {
	return PrepareCertificate(ctx, auth, EnsureFreshCertificate, func(ctx context.Context, a *config.AuthConfig) error {
		// PrepareCertificate holds the process profile's refresh lock from reload
		// through persistence. Only compare credentials after that reload.
		credentials, err := discoveryCredentials(a)
		if err != nil {
			return err
		}
		failure := failures[a.Name]
		if failure.credentials != credentials {
			failure = discoveryFailure{}
		}
		if failure.err != nil && (IsOIDCSignInRefused(failure.err) || TimeNowFn().Before(failure.retryAt)) {
			return failure.err
		}
		var budget ReissueBudget
		err = budget.Reissue(ctx, a, refresh)
		if err == nil {
			delete(failures, a.Name)
			return nil
		}
		// A successful token exchange can precede a failed certificate request.
		// Remember the rotated token so the next scan observes the same failure.
		if rotated, e := discoveryCredentials(a); e == nil {
			credentials = rotated
		}
		delay := min(15*time.Minute, max(time.Minute, 2*failure.delay))
		failures[a.Name] = discoveryFailure{credentials: credentials, delay: delay, retryAt: TimeNowFn().Add(delay), err: err}
		return err
	}, nil)
}
