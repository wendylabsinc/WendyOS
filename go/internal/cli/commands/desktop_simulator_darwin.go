//go:build darwin && !ios

package commands

import (
	"context"
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/simulator"
)

// DesktopSimulators reuses the CLI's image, firmware, lifecycle and readiness
// checks. The native app does not maintain a second simulator registry.
func DesktopSimulators() simulator.Backend {
	b := simulatorBackend()
	start := b.Start
	b.Start = func(ctx context.Context, name string) (*simulator.Info, error) {
		store, err := vm.NewStore()
		if err != nil {
			return nil, err
		}
		profile, exists, err := store.ReadRobotProfile(name)
		if err != nil {
			return nil, err
		}
		if exists {
			runtime, err := robotRuntimeForKind(profile.Kind)
			if err != nil {
				return nil, err
			}
			if err := runtime.validateSource(name, profile); err != nil {
				return nil, err
			}
		}
		return start(ctx, name)
	}
	return b
}

// Recovery is derived from the actual CLI error type, never from display text.
func DesktopSimulatorRecovery(err error) int {
	var source *robotSourceMismatchError
	if errors.As(err, &source) {
		return 1
	}
	var agent *robotAgentCapabilityError
	if errors.As(err, &agent) {
		return 2
	}
	return 0
}

func DesktopUpdateSimulatorRuntime(ctx context.Context, name string) error {
	return runRobotLifecycle(ctx, "update", name)
}
