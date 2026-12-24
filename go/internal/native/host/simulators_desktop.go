//go:build (darwin && !ios) || (linux && !android) || windows

package host

import (
	"github.com/wendylabsinc/wendy/go/internal/cli/commands"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentupgrade"
	"github.com/wendylabsinc/wendy/go/internal/shared/deviceconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/lanprobe"
	"github.com/wendylabsinc/wendy/go/internal/shared/litesim"
	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
	"github.com/wendylabsinc/wendy/go/internal/shared/nearby"
	"github.com/wendylabsinc/wendy/go/simulator"
)

// Simulators configures the local VM service for desktop clients. Creation,
// boot and agent repair run without terminal UI or implicit tool installation.
func Simulators() managedvm.Service {
	probe := lanprobe.NewSimulator()
	waiter := managedvm.Waiter{
		Connect:              probe.Connect,
		RecordHostname:       nearby.RecordVMHostname,
		AuthenticationFailed: lanprobe.SimulatorAuthenticationFailed,
	}
	return managedvm.NewService(managedvm.Adapters{
		Deploy:       commands.SimulatorAdapters().Deploy,
		Create:       managedvm.LocalCreator(litesim.Create).Create,
		Boot:         managedvm.LocalLauncher(litesim.EnsureESPEmulator).Boot,
		Agent:        waiter.Agent,
		Lite:         litesim.Connect,
		Hostname:     probe.Hostname,
		ConnectAgent: probe.Connect,
		InstallAgent: agentupgrade.InstallSimulatorAgent,
	})
}

func transport() deviceconnect.Transport {
	return deviceconnect.New(Simulators().Connect)
}

func simulatorBackend() simulator.Backend {
	return Simulators().Backend()
}
