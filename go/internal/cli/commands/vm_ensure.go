package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	wendymcp "github.com/wendylabsinc/wendy/go/internal/shared/mcp"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// errSimulatorUnavailable marks a failure to bring up the selected simulator.
// resolveWithCloudFallback must not answer it with a cloud tunnel: the user
// named a local VM, and quietly deploying to a cloud device instead would land
// the app on an entirely different machine.
var errSimulatorUnavailable = errors.New("simulator unavailable")

var vmDetachSupportedFn = vm.DetachSupported

func simulatorForegroundHint(name string, create bool) string {
	command := fmt.Sprintf("'wendy vm start %s'", name)
	if create {
		command = fmt.Sprintf("'wendy vm create %s --profile generic', then %s", name, command)
	}
	return "Run " + command + " in a separate terminal and keep it open. " +
		"Local app builds, managed robot simulators, and automatic port forwarding require macOS or Linux; on Windows, run Wendy inside WSL2."
}

// markSimulatorUnavailable tags err so resolveWithCloudFallback will not answer
// it by deploying to a cloud device -- without stacking a second copy of the
// prefix onto an error that already carries one.
func markSimulatorUnavailable(err error) error {
	if errors.Is(err, errSimulatorUnavailable) {
		return err
	}
	return fmt.Errorf("%w: %w", errSimulatorUnavailable, err)
}

// simulatorPortSearchTries bounds the scan for a free forward. Eight spans is
// enough to step past a busy development machine without hunting forever.
const simulatorPortSearchTries = 8

// simulatorBootTimeout scales the wait with the VM's acceleration: an
// accelerated guest boots in seconds, while an emulated one runs every
// instruction in software and a cold WendyOS boot takes minutes. A running VM
// reports the acceleration it was started with; a stopped one gets what its
// recorded architecture would get on this host.
func simulatorBootTimeout(name string) time.Duration {
	accel := vm.AccelFor(vm.ArchARM64, runtime.GOOS, runtime.GOARCH)
	if st, err := vmStatusFn(name); err == nil {
		if st.Running && st.State.Accel != "" {
			accel = st.State.Accel
		} else {
			accel = vm.AccelFor(st.Meta.GuestArch(), runtime.GOOS, runtime.GOARCH)
		}
	}
	if accel == vm.AccelTCG {
		return 5 * time.Minute
	}
	return 90 * time.Second
}

// ensureSimulatorRunning brings name to a running state and returns the address
// its agent is forwarded to, plus whether this call is what started it.
//
// Starting a VM only gets QEMU running; the guest still has to boot, so a
// caller must wait for the agent before dialling.
func ensureSimulatorRunning(ctx context.Context, name string) (addr string, started bool, err error) {
	store, err := vm.NewStore()
	if err != nil {
		return "", false, err
	}
	st, err := store.Status(name)
	if err != nil {
		return "", false, err
	}
	resources, err := simulatorResources(store, name)
	if err != nil {
		return "", false, err
	}
	if st.Running {
		if st.State.AgentPort != 0 {
			return fmt.Sprintf("127.0.0.1:%d", st.State.AgentPort), false, nil
		}
		// Running with no forwarded port: either shared networking, which has no
		// loopback address at all, or a run that has not recorded one yet.
		// Restarting it would only fail on the lock it already holds.
		if st.State.NetMode == vm.NetShared {
			return "", false, fmt.Errorf("%w: %s uses shared networking, so it has no loopback address; "+
				"find it with 'wendy discover'", errSimulatorUnavailable, name)
		}
		return "", false, fmt.Errorf("VM %q is starting; retry in a moment", name)
	}

	if !st.Exists {
		// Ahead of the port scan below, which costs a bind and a close per
		// candidate and would otherwise run for a VM that was never created.
		return "", false, fmt.Errorf("%w: no VM named %q; create it with 'wendy vm create %s'",
			errSimulatorUnavailable, name, name)
	}
	if !vmDetachSupportedFn() {
		return "", false, fmt.Errorf("%w; %s", vm.ErrDetachUnsupported, simulatorForegroundHint(name, false))
	}

	// resolveVMSpec re-checks the winner, so this only has to find a candidate.
	port, err := vm.PickHostPort(st.Meta.AgentPort, simulatorPortSearchTries)
	if err != nil {
		return "", false, err
	}
	spec, store, err := resolveVMSpec(name, vmStartOptions{
		netMode:   string(vm.NetUser),
		hostPort:  port,
		memoryMiB: resources.memoryMiB,
		cpus:      resources.cpus,
	})
	if err != nil {
		return "", false, err
	}
	if _, err := store.StartDetached(spec); err != nil {
		if !errors.Is(err, vm.ErrAlreadyRunning) {
			return "", false, err
		}
		// Another process won the race. Its forward is the live one, so re-read
		// the record rather than returning the port we picked and never bound.
		st, err := store.Status(name)
		if err != nil {
			return "", false, err
		}
		if !st.Running || st.State.AgentPort == 0 {
			return "", false, fmt.Errorf("VM %q is starting elsewhere; retry in a moment", name)
		}
		return fmt.Sprintf("127.0.0.1:%d", st.State.AgentPort), false, nil
	}

	// Sticky, so a VM pushed off the default port keeps the address next time.
	// Skipped when the record could not be read: writing it back would persist
	// an empty one and lose the VM's provenance.
	_ = store.RecordAgentPort(name, port)
	return fmt.Sprintf("127.0.0.1:%d", port), true, nil
}

// waitForSimulatorAgent polls addr until the guest agent answers or the budget
// expires; the budget is long because a cold boot under emulation is minutes.
//
// Readiness is a completed GetAgentVersion, not a dial: gRPC connects lazily,
// so dialling a still-booting guest succeeds and fails only on the first call.
func waitForSimulatorAgent(ctx context.Context, name, addr string, budget time.Duration) (*grpcclient.AgentConnection, error) {
	deadline := time.Now().Add(budget)
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conn, resp, err := connectSimulatorAgent(waitCtx, name, addr)
		if err == nil {
			_ = vmRecordHostnameFn(name, resp.GetHostname())
			return conn, nil
		}
		// An unreachable pinned endpoint is expected during boot. An explicit
		// authentication failure needs user action, not another boot retry.
		if simulatorAuthenticationFailed(err) {
			return nil, err
		}
		// Under emulation the budget is five minutes. Without this, a guest that
		// died on its first instruction is waited out in full.
		if !simulatorStillRunning(name) {
			return nil, fmt.Errorf("VM %q stopped while waiting for its agent", name)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the simulator did not answer on %s within %s: %w", addr, budget, err)
		}
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("the simulator did not answer on %s within %s: %w", addr, budget, err)
		case <-time.After(2 * time.Second):
		}
	}
}

// simulatorAuthenticationFailed distinguishes a responding peer rejecting
// authentication from an agent that has not started listening yet.
func simulatorAuthenticationFailed(err error) bool {
	var orgMismatch orgMismatchDeviceError
	return errors.Is(err, errDeviceIdentityRefused) ||
		errors.Is(err, errTLSHandshakeRejected) ||
		errors.As(err, &orgMismatch) ||
		status.Code(err) == codes.Unauthenticated ||
		status.Code(err) == codes.PermissionDenied
}

// VM aliases carry identity separately from their current loopback port. Never
// consult a localhost pin or session cached for an unrelated VM/container.
func connectSimulatorAgent(ctx context.Context, name, addr string) (*grpcclient.AgentConnection, *agentpb.GetAgentVersionResponse, error) {
	// A reconnect passes conn.Addr, the mTLS forward; dial the plaintext
	// forward so the ladder never tries a port QEMU does not forward.
	addr = vmAgentForwardAddr(name, addr)
	conn, resp, err := probeSimulatorAgent(ctx, name, addr)
	if err != nil {
		return nil, nil, err
	}
	if err := enforceDevicePin(vmDeviceIDPrefix+name, conn); err != nil {
		conn.Close()
		return nil, nil, err
	}
	conn.SimulatorName = name
	return conn, resp, nil
}

// Discovery honors existing pins through the ladder, but does not enroll a
// merely-listed VM into the user's device-pin config as a side effect of scan.
func probeSimulatorAgent(ctx context.Context, name, addr string) (*grpcclient.AgentConnection, *agentpb.GetAgentVersionResponse, error) {
	key := vmDeviceIDPrefix + name
	conn, _, err := dialAgentLadderFn(ctx, newDialTarget(key, addr))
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

// simulatorStillRunning reports whether name is up. A store it cannot read
// answers true: an unreadable store is no evidence the VM died, and giving up
// on it would abort a boot that is going fine.
func simulatorStillRunning(name string) bool {
	store, err := vm.NewStore()
	if err != nil {
		return true
	}
	st, err := store.Status(name)
	if err != nil {
		return true
	}
	// Only a VM the store knows about can be known to have died. No record at
	// all is inconclusive, not evidence of death.
	return !st.Exists || st.Running
}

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

	picked := &SelectedDevice{Agent: conn, PinKey: vmDeviceIDPrefix + choice.Name}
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

// simulatorAliases name the implicit simulator without the user having to know
// the VM's name or its forwarded port.
var simulatorAliases = map[string]bool{"sim": true, "simulator": true}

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
	name := ""
	switch {
	case simulatorAliases[device]:
		name = defaultSimulatorVMName
	case strings.HasPrefix(device, vmDeviceIDPrefix):
		name = strings.TrimPrefix(device, vmDeviceIDPrefix)
	default:
		return "", false, nil
	}
	if err := vm.ValidName(name); err != nil {
		// Wrapped, so resolveWithCloudFallback does not answer a malformed VM
		// name by deploying to a cloud device instead.
		return "", false, fmt.Errorf("%w: %w", errSimulatorUnavailable, err)
	}
	return name, true, nil
}
