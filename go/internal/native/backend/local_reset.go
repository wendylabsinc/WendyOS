package backend

import (
	"fmt"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollflow"
	"github.com/wendylabsinc/wendy/go/internal/shared/unpin"
)

func (b *Backend) PrepareLocalReset(session uint64, account, organization, device string) (enrollflow.ResetPlan, error) {
	ctx, done := b.begin()
	defer done()
	conn, err := b.connection(session)
	if err != nil {
		return enrollflow.ResetPlan{}, err
	}
	return enrollflow.PrepareLocalReset(ctx, conn, account, organization, device, cloudsession.LoadAccount)
}

func (b *Backend) ResetLocalEnrollment(session uint64, account, organization, device, principal, fingerprint string) (bool, error) {
	ctx, done := b.begin()
	defer done()
	conn, err := b.connection(session)
	if err != nil {
		return false, err
	}
	expected := enrollflow.ResetPlan{Principal: principal, Fingerprint: fingerprint}
	// Cleanup failure must still report the confirmed reset so it is never retried.
	completed, err := enrollflow.ResetLocal(ctx, conn, account, organization, device, expected, cloudsession.LoadAccount)
	if !completed || err != nil {
		return completed, err
	}
	identity, err := certs.ParsePrincipal(expected.Principal)
	if err != nil {
		return true, fmt.Errorf("reset completed, but local identity cleanup failed: %w", err)
	}
	if err := config.Update(func(cfg *config.Config) (bool, error) { unpin.ClearPinsForIdentity(cfg, identity); return true, nil }); err != nil {
		return true, fmt.Errorf("reset completed, but this app's identity pins could not be cleared: %w", err)
	}
	return true, nil
}
