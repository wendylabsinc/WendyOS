//go:build !ios && !android

// Package permission checks whether this process has OS permission to use
// Bluetooth Low Energy, before any scan or connection touches the platform's
// BLE stack for the first time.
package permission

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"

	"github.com/wendylabsinc/wendy/go/internal/shared/ble/scan"
)

// CheckArg is the hidden CLI subcommand a caller re-execs itself as to run
// the actual platform probe (scan.RunBLECheck) in a disposable child
// process. cmd/wendy registers the other half of this contract: a hidden
// command named CheckArg that runs the probe and exits with its result.
const CheckArg = "__ble-check"

// Cache success and inconclusive subprocess failures (repeating an OS abort
// can generate a crash report on every retry). Explicit adapter and permission
// states can change while the local router runs and are checked again.
var (
	mu          sync.Mutex
	resolved    bool
	resolvedErr error
)

// runCheck execs exe as CheckArg and reports the probe's outcome. A package
// var, following this codebase's seam convention (see blePreflightFn et al.
// in shared/discovery/ble_lite_discovery.go), so a test can replace it
// without a real subprocess, cgo, or CoreBluetooth. Production never
// reassigns it.
var runCheck = func(ctx context.Context, exe string) error {
	cmd := exec.CommandContext(ctx, exe, CheckArg)
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd.Run()
}

// Preflight verifies BLE access is available before any scanner or GATT
// connection touches the platform Bluetooth stack. Touching CoreBluetooth
// for the first time in a process without Bluetooth TCC permission can
// SIGABRT the whole process instead of returning an error; running that
// first touch in a disposable child re-exec'd with CheckArg means only the
// child dies, and this process gets back a clean error instead.
func Preflight(ctx context.Context) error {
	mu.Lock()
	defer mu.Unlock()
	if resolved {
		return resolvedErr
	}

	exe, exeErr := os.Executable()
	if exeErr != nil {
		// Never fall through to a potentially fatal CoreBluetooth call
		// when the isolated permission check could not run.
		return scan.CheckFailed
	}

	if runErr := runCheck(ctx, exe); runErr != nil {
		// A subprocess killed by exec.CommandContext's Cancel because ctx
		// ended does NOT return context.Canceled/DeadlineExceeded from
		// Run(): os/exec's Wait() prefers the child's own exit error (e.g.
		// "signal: killed") over the context error whenever the process
		// actually exited non-zero, which is exactly what a killed process
		// does. So errors.Is(runErr, context.Canceled) would miss this, the
		// common, case — checking ctx.Err() after the fact is the only
		// reliable signal. (A genuine failure that happens to coincide with
		// an unrelated ctx cancellation is misclassified as inconclusive
		// too, but that only costs one harmless extra retry later — never a
		// stuck false negative, which is the failure mode being fixed here.)
		if ctx.Err() != nil {
			return fmt.Errorf("Bluetooth preflight interrupted: %w", ctx.Err())
		}
		var exit interface{ ExitCode() int }
		if errors.As(runErr, &exit) {
			switch code := scan.Failure(exit.ExitCode()); code {
			case scan.PermissionDenied, scan.Restricted, scan.PoweredOff, scan.Unsupported, scan.AdapterTimeout:
				return code
			}
		}
		resolvedErr = scan.CheckFailed
		resolved = true
		return resolvedErr
	}

	resolved = true
	return nil
}
