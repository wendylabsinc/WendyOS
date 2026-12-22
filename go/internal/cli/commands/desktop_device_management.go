package commands

import (
	"context"
	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

func DesktopManageDevice(ctx context.Context, conn *grpcclient.AgentConnection, account, organization, device, name string, remove bool) error {
	return (accountops.Services{Refresh: cloudaccess.EnsureCloudAccessToken}).ManageDevice(ctx, conn, account, organization, device, name, remove)
}
