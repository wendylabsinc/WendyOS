package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// Interactive enrollment always asks which organization to use. The saved
// default positions the picker cursor, but does not skip the choice.
func resolveEnrollmentAuthEntry(cloudGRPC string, orgOverride int32) (*config.AuthConfig, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("loading config: %w", err)
	}
	var pick config.SessionPicker
	if !jsonOutput && isInteractiveTerminal() {
		pick = pickAuthSessionFn
	}
	if pick == nil || orgOverride != 0 || len(cfg.Auth) == 0 {
		return config.ResolveAuth(cfg, cloudGRPC, pick)
	}
	if cloudGRPC != "" {
		filtered := *cfg
		filtered.Auth = nil
		for _, auth := range cfg.Auth {
			if auth.CloudGRPC == cloudGRPC {
				filtered.Auth = append(filtered.Auth, auth)
			}
		}
		if len(filtered.Auth) == 0 {
			return config.ResolveAuth(cfg, cloudGRPC, nil)
		}
		cfg = &filtered
	}
	return pick(cfg)
}

// Check again at the enrollment boundary: callers other than the command must
// also stop before prompting for a name or minting a one-use enrollment token.
func validateEnrollmentCertificate(auth *config.AuthConfig) error {
	if auth == nil || len(auth.Certificates) == 0 {
		return fmt.Errorf("selected auth entry has no certificates; run 'wendy auth login --email <your-email>'")
	}
	notAfter, err := cloudaccess.LeafNotAfter(auth.Certificates[0].PemCertificate)
	if err != nil {
		return fmt.Errorf("cannot read enrollment certificate; sign in again with 'wendy auth login --email <your-email>': %w", err)
	}
	if !cloudaccess.TimeNowFn().Before(notAfter) {
		return fmt.Errorf("cannot enroll with %s: %w (expired on %s); run 'wendy auth login --email <your-email>' and retry enrollment; no logout is needed", auth.CloudGRPC, cloudaccess.ErrCertExpired, notAfter.UTC().Format("2006-01-02 15:04 UTC"))
	}
	return nil
}

func prepareEnrollmentAuth(ctx context.Context, auth *config.AuthConfig) (*config.AuthConfig, error) {
	// Preserve opportunistic renewal for certificates that are still valid.
	// Expired certificates cannot use renewal and need a fresh login instead.
	err := validateEnrollmentCertificate(auth)
	if err == nil {
		if rerr := ensureFreshCertificateFn(ctx, auth); rerr != nil {
			reportStaleCertificate(rerr)
		}
		err = validateEnrollmentCertificate(auth)
	}
	if err == nil {
		return auth, nil
	}
	if !errors.Is(err, cloudaccess.ErrCertExpired) || auth.OAuthIssuer == "" || jsonOutput || !isInteractiveTerminal() {
		return nil, err
	}

	fmt.Fprintln(os.Stderr, tui.WarningMessage("Your certificate has expired. Sign in again to continue enrollment."))
	if !confirmFn("Sign in again now and continue enrollment?") {
		return nil, enrollmentSignInDeclinedError{err}
	}
	// Keep the selected realm and custom deployment settings. The legacy
	// dashboard login would discard the OIDC session and use a different API.
	if lerr := performOIDCLoginFn(ctx, oidcReloginOptions(auth)); lerr != nil {
		return nil, fmt.Errorf("signing in before enrollment: %w", lerr)
	}
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("reloading enrollment session: %w", err)
	}
	for i := range cfg.Auth {
		fresh := &cfg.Auth[i]
		if authSessionKey(fresh) != authSessionKey(auth) || strings.TrimSuffix(fresh.OAuthIssuer, "/") != strings.TrimSuffix(auth.OAuthIssuer, "/") {
			continue
		}
		if err := validateEnrollmentCertificate(fresh); err != nil {
			return nil, err
		}
		return fresh, nil
	}
	return nil, fmt.Errorf("sign-in did not replace the selected enrollment session; start enrollment again and select the session")
}

// enrollmentSignInDeclinedError is the expiry error of a session whose owner
// declined to sign in again. It reads and matches as that error; callers that
// can go on without enrolling, such as an install, tell it apart from a
// failure.
type enrollmentSignInDeclinedError struct{ err error }

func (e enrollmentSignInDeclinedError) Error() string { return e.err.Error() }
func (e enrollmentSignInDeclinedError) Unwrap() error { return e.err }
