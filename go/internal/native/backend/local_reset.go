package backend

import (
	"github.com/wendylabsinc/wendy/go/internal/cli/commands"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollflow"
)

func (b *Backend) PrepareLocalReset(session uint64, account, organization, device string) (enrollflow.ResetPlan, error) {
	ctx, done := b.begin()
	defer done()
	conn, err := b.connection(session)
	if err != nil {
		return enrollflow.ResetPlan{}, err
	}
	return commands.DesktopPrepareLocalReset(ctx, conn, account, organization, device)
}
func (b *Backend) ResetLocalEnrollment(session uint64, account, organization, device, principal, fingerprint string) (bool, error) {
	ctx, done := b.begin()
	defer done()
	conn, err := b.connection(session)
	if err != nil {
		return false, err
	}
	return commands.DesktopResetLocalEnrollment(ctx, conn, account, organization, device, enrollflow.ResetPlan{Principal: principal, Fingerprint: fingerprint})
}
