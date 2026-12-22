package browserlogin

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrykey"
	"github.com/wendylabsinc/wendy/go/internal/shared/timeproof"
)

// RefreshOperator renews an OAuth session's primary certificate, refreshes the
// time proof and retries any outstanding registry key registration. Callers
// hold the auth refresh lock and persist the session even when renewal fails.
// The optional reporter receives nonfatal registry errors.
func RefreshOperator(ctx context.Context, auth *config.AuthConfig, report func(error)) error {
	if err := cloudaccess.RefreshOIDCCertificate(ctx, auth, false); err != nil {
		return err
	}
	timeproof.CacheProof(ctx)
	if err := registrykey.Register(ctx, auth); err != nil && report != nil {
		report(err)
	}
	return nil
}
