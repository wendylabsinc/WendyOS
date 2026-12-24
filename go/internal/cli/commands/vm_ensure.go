package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
	wendymcp "github.com/wendylabsinc/wendy/go/internal/shared/mcp"
	"github.com/wendylabsinc/wendy/go/internal/shared/nearby"
	"github.com/wendylabsinc/wendy/go/internal/shared/pintarget"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// errSimulatorUnavailable marks a failure to bring up the selected simulator.
// resolveWithCloudFallback must not answer it with a cloud tunnel: the user
// named a local VM, and quietly deploying to a cloud device instead would land
// the app on an entirely different machine.
var errSimulatorUnavailable = managedvm.ErrUnavailable

var vmDetachSupportedFn = vm.DetachSupported

// markSimulatorUnavailable tags err so resolveWithCloudFallback will not answer
// it by deploying to a cloud device -- without stacking a second copy of the
// prefix onto an error that already carries one.
func markSimulatorUnavailable(err error) error {
	if errors.Is(err, errSimulatorUnavailable) {
		return err
	}
	return fmt.Errorf("%w: %w", errSimulatorUnavailable, err)
}

const simulatorPortSearchTries = managedvm.PortSearchTries

func simulatorBootTimeout(name string) time.Duration {
	return nearby.BootTimeout(vmStatusFn(name))
}

func ensureSimulatorRunning(ctx context.Context, name string) (string, bool, error) {
	return cliVMLauncher().Boot(ctx, name)
}

func waitForSimulatorAgent(ctx context.Context, name, addr string, budget time.Duration) (*grpcclient.AgentConnection, error) {
	w := managedvm.Waiter{Connect: connectSimulatorAgent, RecordHostname: vmRecordHostnameFn, AuthenticationFailed: simulatorAuthenticationFailed}
	return w.Wait(ctx, name, addr, budget)
}

// simulatorAuthenticationFailed distinguishes a responding peer rejecting
// authentication from an agent that has not started listening yet.
func simulatorAuthenticationFailed(err error) bool {
	var orgMismatch agentdial.OrgMismatchDeviceError
	return errors.Is(err, agentdial.ErrDeviceIdentityRefused) ||
		errors.Is(err, agentdial.ErrTLSHandshakeRejected) ||
		errors.As(err, &orgMismatch) ||
		status.Code(err) == codes.Unauthenticated ||
		status.Code(err) == codes.PermissionDenied
}

// VM aliases carry identity separately from their current loopback port. Never
// consult a localhost pin or session cached for an unrelated VM/container.
func connectSimulatorAgent(ctx context.Context, name, addr string) (*grpcclient.AgentConnection, *agentpb.GetAgentVersionResponse, error) {
	// A reconnect passes conn.Addr, the mTLS forward; dial the plaintext
	// forward so the ladder never tries a port QEMU does not forward.
	addr = cliDial.VMAgentForwardAddr(name, addr)
	conn, resp, err := probeSimulatorAgent(ctx, name, addr)
	if err != nil {
		return nil, nil, err
	}
	if err := enforceDevicePin(agentdial.VMDeviceIDPrefix+name, conn); err != nil {
		conn.Close()
		return nil, nil, err
	}
	conn.SimulatorName = name
	return conn, resp, nil
}

// Discovery honors existing pins through the ladder, but does not enroll a
// merely-listed VM into the user's device-pin config as a side effect of scan.
func probeSimulatorAgent(ctx context.Context, name, addr string) (*grpcclient.AgentConnection, *agentpb.GetAgentVersionResponse, error) {
	key := agentdial.VMDeviceIDPrefix + name
	conn, _, err := cliDial.DialTarget(ctx, cliDial.NewTarget(key, addr))
	if err != nil {
		return nil, nil, err
	}
	resp, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, resp, nil
}

func waitForSimulatorReady(ctx context.Context, name, addr string, budget time.Duration) error {
	conn, err := waitForSimulatorAgent(ctx, name, addr, budget)
	if err == nil {
		conn.Close()
	}
	return err
}

func simulatorStillRunning(name string) bool { return managedvm.StillRunning(name) }

// connectSimulatorChoice turns a Simulator-tab selection into a live agent
// connection, provisioning and booting the VM first when needed.
//
// Runs AFTER the picker's tea.Program exits: creating a VM shows downloadImage's
// own progress program, and two Bubble Tea programs cannot share a terminal.
var connectSimulatorChoiceFn = connectSimulatorChoice

func connectSimulatorChoice(ctx context.Context, choice *simulatorChoice, suppressUpdateCheck bool) (*SelectedDevice, error) {
	if choice == nil {
		return nil, fmt.Errorf("no simulator selected")
	}
	// All of this is simulator setup -- the boot wait, an agent update and the
	// robot build -- so none of its progress views rotate tips about projects.
	ctx = withoutProgressHints(ctx)

	if choice.Create {
		if err := createSimulator(choice.Name); err != nil {
			return nil, err
		}
	}

	addr, started, err := ensureSimulatorRunning(ctx, choice.Name)
	if err != nil {
		// Not re-wrapped: ensureSimulatorRunning marks its own failures, and
		// doing it twice printed "simulator unavailable: simulator
		// unavailable: ...".
		return nil, markSimulatorUnavailable(err)
	}
	if isLiteSimulator(choice.Name) {
		return connectLiteSimulator(ctx, choice.Name, addr)
	}
	conn, err := awaitSimulator(ctx, choice.Name, addr, started)
	if err != nil {
		return nil, err
	}

	picked := &SelectedDevice{Agent: conn, PinKey: agentdial.VMDeviceIDPrefix + choice.Name}
	if !suppressUpdateCheck {
		picked.Agent, err = checkAndOfferUpdateFn(ctx, picked.Agent)
		if err != nil {
			return nil, err
		}
	}
	picked.Agent, err = reconcileSimulatorRobotWithAgentUpdate(ctx, picked.Agent)
	if err != nil {
		picked.Agent.Close()
		return nil, markSimulatorUnavailable(err)
	}
	return picked, nil
}

// createSimulator provisions name at the latest release, after asking. Shared
// by the run picker and by discover so pressing "c" does the same thing in
// both: same prompt, same download, same errors.
//
// The caller must not be inside a Bubble Tea program -- the download runs its
// own, and two cannot share a terminal.
var createSimulator = func(name string) error {
	if !vmDetachSupportedFn() {
		return fmt.Errorf("%w: %w; %s", errSimulatorUnavailable, vm.ErrDetachUnsupported, simulatorForegroundHint(name, true))
	}
	if !isInteractiveTerminalFn() && !vmAssumeYes {
		return fmt.Errorf("%w: no simulator yet; create one with 'wendy vm create %s'",
			errSimulatorUnavailable, name)
	}
	profile := "generic"
	if isInteractiveTerminalFn() {
		var err error
		profile, err = pickSimulatorProfileFn()
		if err != nil {
			return err
		}
	}
	if vm.IsLiteProfile(profile) {
		store, err := vm.NewStore()
		if err != nil {
			return err
		}
		_, err = createLiteSimulator(context.Background(), store, wendymcp.SimulatorCreateOptions{Name: name, Profile: profile})
		return err
	}
	if !vmAssumeYes && !confirmFn("Download the WendyOS simulator image and create a VM? This is a one-time download of a few hundred MB.") {
		return ErrUserCancelled
	}
	cliLogln("Creating simulator %q...", name)
	if err := createVM(os.Stderr, name, "", "", defaultSimulatorDiskGiB, false, 0, ""); err != nil {
		return fmt.Errorf("%w: %w", errSimulatorUnavailable, err)
	}
	return attachSimulatorProfile(name, profile)
}

// startSimulatorFn powers 's' on discover's Simulator tab: the same boot, agent
// wait and first-time robot build as --device vm:<name>, after which the
// connection is closed -- discover lists devices, it does not hold one.
//
// Like createSimulator, the caller must not be inside a Bubble Tea program.
var startSimulatorFn = func(ctx context.Context, name string) error {
	cliLogln("Starting simulator %q...", name)
	picked, err := connectSimulatorChoiceFn(ctx, &simulatorChoice{Name: name}, false)
	if err != nil {
		return err
	}
	if picked != nil {
		picked.Agent.Close()
	}
	return nil
}

// simulatorStartOutcome is the status line the Simulator tab shows when it
// comes back. A failure is printed in full as well: the status line holds one
// line, and a boot failure carries the guest's last console output, which
// stays in the terminal once discover exits.
func simulatorStartOutcome(name string, err error) simulatorFlash {
	switch {
	case err == nil:
		return simulatorFlash{msg: fmt.Sprintf("Started %s.", name)}
	case errors.Is(err, ErrUserCancelled), errors.Is(err, tui.ErrCancelled), errors.Is(err, context.Canceled):
		return simulatorFlash{msg: fmt.Sprintf("Start of %s cancelled.", name)}
	}
	cliLogln("Could not start %s: %v", name, err)
	msg, rest, multiline := strings.Cut(err.Error(), "\n")
	if multiline && strings.TrimSpace(rest) != "" {
		msg += " (full output is printed when you quit)"
	}
	return simulatorFlash{msg: fmt.Sprintf("Could not start %s: %s", name, msg), isErr: true}
}

// awaitSimulator waits under a spinner for the guest agent to answer. Shared by
// the picker and the --device alias so both wait the same way: "running" means
// QEMU is up, not that the guest has finished booting.
func awaitSimulator(ctx context.Context, name, addr string, booting bool) (*grpcclient.AgentConnection, error) {
	return awaitSimulatorWith(ctx, name, addr, booting,
		func(c context.Context) (*grpcclient.AgentConnection, error) {
			return waitForSimulatorAgent(c, name, addr, simulatorBootTimeout(name))
		})
}

// awaitSimulatorWith runs wait under a spinner where there is a terminal for
// one, and turns a timeout into the guest's own last words.
func awaitSimulatorWith(ctx context.Context, name, addr string, booting bool,
	wait func(context.Context) (*grpcclient.AgentConnection, error),
) (*grpcclient.AgentConnection, error) {
	label := fmt.Sprintf("Connecting to simulator %s...", name)
	if booting {
		label = fmt.Sprintf("Booting simulator %s (first boot under emulation takes a few minutes)...", name)
	}
	if isRobotTour(ctx) {
		label = "Connecting to your robot..."
		if booting {
			label = "Starting your robot..."
		}
	}

	var conn *grpcclient.AgentConnection
	var err error
	if isInteractiveTerminalFn() {
		// Booting the simulator is setup, like the robot build after it: tips
		// about scaffolding projects would only distract from the wait.
		conn, err = runAgentConnectionSpinner(withoutProgressHints(ctx), label, wait)
	} else {
		// The spinner needs a TTY it cannot open here, and `--device sim` has
		// to work from a script. Wait the same way, just without the animation.
		cliLogln("%s", label)
		conn, err = wait(ctx)
	}
	if err != nil {
		if errors.Is(err, ErrUserCancelled) || errors.Is(err, context.Canceled) {
			return nil, err
		}
		if simulatorAuthenticationFailed(err) {
			// Boot output cannot explain a rejected certificate. Preserve the
			// actionable error and its type without appending the login banner.
			return nil, markSimulatorUnavailable(err)
		}
		// A silent timeout after minutes of waiting is the worst outcome, so
		// hand back what the guest actually printed.
		return nil, fmt.Errorf("%w: %w%s", errSimulatorUnavailable, err, vmConsoleTail(name))
	}
	return conn, nil
}

// awaitSimulatorReady waits for the guest agent without building a connection.
// The --device path dials again through the ordinary ladder, so minting one
// here would mean two handshakes and a connection nobody health-checked.
func awaitSimulatorReady(ctx context.Context, name, addr string, booting bool) error {
	_, err := awaitSimulatorWith(ctx, name, addr, booting,
		func(c context.Context) (*grpcclient.AgentConnection, error) {
			if err := waitForSimulatorReady(c, name, addr, simulatorBootTimeout(name)); err != nil {
				return nil, err
			}
			return nil, nil
		})
	return err
}

const defaultSimulatorDiskGiB = 16

// resolveVMAlias turns "sim", "simulator" or "vm:<name>" into the loopback
// address that VM's agent is forwarded to, starting it if it is not running.
// matched is false for anything that does not name a VM, which is left alone.
func resolveVMAlias(ctx context.Context, device string) (addr string, matched bool, err error) {
	name, matched, err := simulatorName(device)
	if err != nil || !matched {
		return "", matched, err
	}
	addr, started, err := ensureSimulatorRunning(ctx, name)
	if err != nil {
		return "", false, markSimulatorUnavailable(err)
	}
	if err := awaitSimulatorReady(ctx, name, addr, started); err != nil {
		return "", false, err
	}
	return addr, true, nil
}

func simulatorName(device string) (string, bool, error) {
	name, matched, err := pintarget.SimulatorName(device)
	if err != nil {
		return "", false, fmt.Errorf("%w: %w", errSimulatorUnavailable, err)
	}
	return name, matched, nil
}

func simulatorForegroundHint(name string, create bool) string {
	return managedvm.ForegroundHint(name, create)
}
