//go:build darwin && !ios

package host

import (
	"github.com/wendylabsinc/wendy/go/internal/cli/commands"
	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
)

// Simulators configures the Mac app's local VM service with the product's
// existing image downloader, firmware builder, VM transport and upgrader.
func Simulators() managedvm.Service {
	return managedvm.NewService(commands.SimulatorAdapters())
}
