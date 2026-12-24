package commands

import (
	"context"
	"fmt"
	"runtime"

	"github.com/wendylabsinc/wendy/go/internal/shared/litesim"
)

var emulator = litesim.Emulator{ApproveInstall: approveESPEmulatorInstall}

func ensureESPEmulator(ctx context.Context) (string, error) {
	return emulator.Ensure(ctx, runtime.GOOS, runtime.GOARCH)
}

func approveESPEmulatorInstall() error {
	if jsonOutput || (!isInteractiveTerminalFn() && !vmAssumeYes) {
		return fmt.Errorf("ESP32 Emulator is required; rerun the VM command interactively or with --yes, without --json, to download and verify Espressif's installer")
	}
	if !vmAssumeYes && !confirmFn("Do you want to install the ESP32 Emulator?") {
		return ErrUserCancelled
	}
	return nil
}
