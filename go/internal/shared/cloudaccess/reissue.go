package cloudaccess

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

const certificateReissueTimeout = 30 * time.Second

// Shared by preflight and connection recovery. Keep the outcome, including a
// permanent refusal, so repeated targets in one invocation cannot spend again.
// The config's auth-refresh lock also covers reload, issuance and persistence.
type ReissueBudget struct {
	sync.Mutex
	attempted bool
	err       error
}

// Reissue runs with the auth-refresh lock held. An explicit
// refresh-certs command is independent of this automatic recovery budget.
func (budget *ReissueBudget) Reissue(ctx context.Context, auth *config.AuthConfig, refresh func(context.Context, *config.AuthConfig) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	current, err := config.ResolveAuth(cfg, "", nil)
	if err != nil {
		return err
	}
	if current.Name != auth.Name || !SameOAuthSession(current, auth) {
		// A saved selector can use its own still-valid certificate without
		// spending another context's sign-in or reporting a failed operation.
		notAfter, expiryErr := LeafNotAfterFn(auth.Certificates[0].PemCertificate)
		if expiryErr == nil && TimeNowFn().Before(notAfter) {
			return nil
		}
		return fmt.Errorf("certificate belongs to context %q; run 'wendy auth use %s', then 'wendy auth refresh-certs', then retry", auth.Name, auth.Name)
	}
	budget.Lock()
	defer budget.Unlock()
	if budget.attempted {
		if budget.err != nil {
			return budget.err
		}
		return errors.New("automatic certificate re-issue already attempted in this invocation; run 'wendy auth refresh-certs' explicitly")
	}
	budget.attempted = true
	reissueCtx, cancel := context.WithTimeout(ctx, certificateReissueTimeout)
	defer cancel()
	// Post-expiry re-issuance goes ahead of Sem agreeing the AAA §5.2 contract sentence.
	// If he objects, follow up: renew only before expiry, otherwise ask the user to sign in again.
	// https://linear.app/wendylabsinc/issue/WDY-4006
	err = refresh(reissueCtx, auth)
	// Auth may have rotated the handle before issuance or validation failed.
	// A persistence failure must remain fatal even if the held leaf is valid.
	// SECURITY: PersistOAuthSession uses config.Save's existing platform
	// secret store and atomic 0600 config replacement under the auth lock.
	if saveErr := PersistOAuthSession(auth); saveErr != nil {
		err = CertificatePersistenceError{errors.Join(err, saveErr)}
	}
	budget.err = err
	return err
}

type CertificatePersistenceError struct{ Cause error }

func (e CertificatePersistenceError) Unwrap() error { return e.Cause }
func (e CertificatePersistenceError) Error() string { return e.Cause.Error() }
