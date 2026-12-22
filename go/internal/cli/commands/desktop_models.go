package commands

import (
	"context"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/modelruntime"
)

// DesktopEnsureModelRuntime supplies registration policy for interactive accounts.
func DesktopEnsureModelRuntime(ctx context.Context, conn *grpcclient.AgentConnection, port, accelerator uint32, portOccupied func() bool, progress func(string)) error {
	return modelruntime.Ensure(ctx, conn.ContainerService, port, accelerator, portOccupied, progress, func(ctx context.Context, name string) error {
		return registerCloudApps(ctx, conn, []string{name}, false)
	})
}
