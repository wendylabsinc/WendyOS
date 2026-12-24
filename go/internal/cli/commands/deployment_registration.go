package commands

import (
	"context"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

type deploymentProvisioningClient = accountops.ProvisioningClient
type deploymentProvisioningService = accountops.ProvisioningService

func registerDeviceApps(ctx context.Context, provisioning deploymentProvisioningClient, appIDs []string, loadConfig func() (*config.Config, error), register accountops.Registration) error {
	return accountops.RegisterDeviceApps(ctx, provisioning, appIDs, loadConfig, register)
}

func registerAppsWithCloud(ctx context.Context, auth *config.AuthConfig, device *agentpb.ProvisionedResponse, appIDs []string) error {
	return (accountops.Services{Refresh: cloudaccess.EnsureCloudAccessToken, Report: cliLogln}).RegisterApps(ctx, auth, device, appIDs)
}
func registerCloudApps(ctx context.Context, conn *grpcclient.AgentConnection, appIDs []string, skip bool) error {
	if skip {
		cliLogln("Cloud app registration skipped (--skip-cloud-registration).")
		return nil
	}
	accounts := accountops.Services{Refresh: cloudaccess.EnsureCloudAccessToken, Report: cliLogln}
	if err := accounts.RegisterDeployment(ctx, conn, appIDs); err != nil {
		return fmt.Errorf("registering deployment with Cloud: %w; use --skip-cloud-registration for an offline deployment", err)
	}
	return nil
}
