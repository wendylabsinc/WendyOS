package commands

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectports"
)

var forwardVMPorts func(context.Context, string, []int) error

func prepareVMAppPorts(ctx context.Context, conn *grpcclient.AgentConnection, configs ...*appconfig.AppConfig) error {
	return (projectports.Policy{VMStatuses: cliDial.VMStatuses, Forward: forwardVMPorts}).PrepareVMAppPorts(ctx, conn, configs...)
}
