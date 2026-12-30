package commands

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/litesim"
	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/simulator"
)

func simulatorBackend() simulator.Backend {
	return managedvm.NewService(SimulatorAdapters()).Backend()
}

// SimulatorAdapters supplies platform-dependent boot, firmware, build and
// update operations without the interactive robot setup prompts.
func SimulatorAdapters() managedvm.Adapters {
	return simulatorAdapters(deployManagedRobot)
}

func simulatorAdapters(deploy func(context.Context, *grpcclient.AgentConnection, managedvm.Project) error) managedvm.Adapters {
	return managedvm.Adapters{
		// Native and MCP callers own stdout and terminal input. Keep both
		// build and upload progress on the plain stderr path.
		Deploy: func(ctx context.Context, conn *grpcclient.AgentConnection, project managedvm.Project) error {
			return deploy(context.WithValue(ctx, detachedJSONRunKey{}, true), conn, project)
		},
		Boot:         ensureSimulatorRunning,
		Agent:        awaitSimulator,
		Hostname:     askVMHostname,
		Lite:         litesim.Connect,
		ConnectAgent: simulatorUpdateConnect,
		InstallAgent: installSimulatorAgent,
		Create: func(ctx context.Context, store *vm.Store, opts simulator.CreateOptions) (*simulator.Info, error) {
			return createMCPSimulator(ctx, store, opts, managedvm.FetchImage)
		},
	}
}

func createMCPSimulator(ctx context.Context, store *vm.Store, opts simulator.CreateOptions, resolve managedvm.ImageResolver) (*simulator.Info, error) {
	creator := managedvm.Creator{Lite: createLiteSimulator, Resolve: resolve, Space: vmDiskAvailBytes, DefaultArch: defaultGuestArchFn}
	return creator.Create(ctx, store, opts)
}
