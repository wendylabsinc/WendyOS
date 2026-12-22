package commands

import (
	"context"
	"fmt"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/shared/litesim"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/simulator"
)

func createLiteSimulator(ctx context.Context, store *vm.Store, opts simulator.CreateOptions) (*simulator.Info, error) {
	return litesim.CreateWithBuilder(ctx, store, opts, buildSimulatorFirmware)
}

func buildSimulatorFirmware(ctx context.Context, opts simulator.CreateOptions) ([]byte, string, error) {
	// Stdout carries the MCP JSON-RPC stream.
	fw, err := buildLiteFirmwareFn(ctx, liteBuildOptions{
		nightly: opts.Nightly, version: opts.Version, simulator: opts.Profile,
		out: os.Stderr, versionHint: liteSimulatorVersionHint(opts.Name, opts.Profile),
	})
	if err != nil {
		return nil, "", err
	}
	return fw.img.Bytes(), fw.src.Version, nil
}

// liteSimulatorVersionHint is the hint of a Wendy Lite version that cannot
// be built, for the simulator name of the profile.
func liteSimulatorVersionHint(name, profile string) string {
	return fmt.Sprintf("Specify a Wendy Lite version: wendy vm create %s --profile %s --version <version>", name, profile)
}

func isLiteSimulator(name string) bool {
	store, err := vm.NewStore()
	if err != nil || vm.ValidName(name) != nil {
		return false
	}
	meta, ok := store.ReadMeta(name)
	return ok && vm.IsLiteProfile(meta.Profile)
}

func connectLiteSimulator(ctx context.Context, name, addr string) (*SelectedDevice, error) {
	device, err := litesim.Connect(ctx, name, addr)
	if err != nil {
		return nil, err
	}
	return &SelectedDevice{External: device, Provider: &providers.MicroWendyProvider{}, Selector: device.ID}, nil
}
