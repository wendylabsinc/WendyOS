package commands

import (
	"context"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollflow"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

type DesktopLocalResetPlan = enrollflow.ResetPlan

func DesktopPrepareLocalReset(ctx context.Context, conn *grpcclient.AgentConnection, account, organization, device string) (DesktopLocalResetPlan, error) {
	return enrollflow.PrepareLocalReset(ctx, conn, account, organization, device, desktopCloudAuth)
}

// Local pin cleanup is caller policy. A failed cleanup must still report the
// confirmed reset so the caller does not repeat it.
func DesktopResetLocalEnrollment(ctx context.Context, conn *grpcclient.AgentConnection, account, organization, device string, expected DesktopLocalResetPlan) (bool, error) {
	completed, err := enrollflow.ResetLocal(ctx, conn, account, organization, device, expected, desktopCloudAuth)
	if !completed || err != nil {
		return completed, err
	}
	identity, err := certs.ParsePrincipal(expected.Principal)
	if err != nil {
		return true, fmt.Errorf("reset completed, but local identity cleanup failed: %w", err)
	}
	if err := config.Update(func(cfg *config.Config) (bool, error) { clearPinsForIdentity(cfg, identity); return true, nil }); err != nil {
		return true, fmt.Errorf("reset completed, but this app's identity pins could not be cleared: %w", err)
	}
	return true, nil
}
