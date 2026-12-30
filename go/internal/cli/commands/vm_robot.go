package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentupgrade"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectports"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/simulator"
)

const (
	go2RuntimeAppID   = vm.Go2AppID
	g1RuntimeAppID    = vm.G1AppID
	so101RuntimeAppID = vm.SO101AppID
	r2RuntimeAppID    = vm.R2AppID
)

// Tests provide a temporary store without redirecting the user's home or
// inspecting any real VM. Every production call uses the standard VM store.
var robotVMStore = vm.NewStore
var robotSandboxPort = (*vm.Store).EnsureRobotSandboxPort

var pickSimulatorProfileFn = func() (string, error) {
	return pickFromItems("Choose a simulator", []tui.PickerItem{
		{Name: "Wendy Lite native ESP-IDF (ESP32-C6)", Description: "Native apps with OTA firmware slots", Value: vm.ProfileWendyLiteNative},
		{Name: "Wendy Lite WASM (ESP32-C6)", Description: "Real firmware with emulated Wi-Fi; offers emulator installation", Value: vm.ProfileWendyLite},
		{Name: "Generic WendyOS", Description: "An ordinary VM for application development", Value: "generic"},
		{Name: "Unitree Go2", Description: "A walking virtual robot with ROS 2 and a MuJoCo sandbox", Value: "go2"},
		{Name: "LeRobot SO-101 follower", Description: "A virtual six-joint arm with a MuJoCo sandbox", Value: vm.RobotKindSO101},
		{Name: "Unitree G1", Description: "A humanoid virtual robot with ROS 2 and a MuJoCo sandbox", Value: "g1"},
		{Name: "Yahboom ROSMASTER R2", Description: "An Ackermann car with ROS 2 and a 3D driving sandbox", Value: vm.RobotKindRosmasterR2},
	})
}

func validateSimulatorProfile(kind string) error {
	if !vm.IsLiteProfile(kind) && kind != "generic" && kind != vm.RobotKindGo2 && kind != vm.RobotKindG1 && kind != vm.RobotKindRosmasterR2 && kind != vm.RobotKindSO101 {
		return fmt.Errorf("unsupported simulator profile %q; choose generic, go2, g1, so101, rosmaster-r2, wendy-lite or wendy-lite-native", kind)
	}
	return nil
}

func attachSimulatorProfile(name, kind string) error {
	if err := attachSimulatorProfileQuiet(name, kind); err != nil {
		return err
	}
	if kind == "generic" {
		return nil
	}
	runtime, err := managedvm.RuntimeForKind(kind)
	if err != nil {
		return err
	}
	cliLogln("%s profile created. Run 'wendy vm robot start %s' or connect to vm:%s to build and start its robot runtime.", runtime.Name, name, name)
	return nil
}

// The tour continues directly into startup, so it does not need standalone
// profile creation instructions.
func attachSimulatorProfileQuiet(name, kind string) error {
	if err := validateSimulatorProfile(kind); err != nil {
		return err
	}
	if kind == "generic" {
		return nil
	}
	if err := vm.ValidName(name); err != nil {
		return err
	}
	runtime, err := managedvm.RuntimeForKind(kind)
	if err != nil {
		return err
	}
	profile, err := vm.NewRobotProfile(kind, runtime.SourceDigest(), runtime.PolicyBundle)
	if err != nil {
		return err
	}
	store, err := robotVMStore()
	if err != nil {
		return err
	}
	// Configuration requires an existing VM, and must not create lifecycle
	// files for a misspelled name. CreateRobotProfile repeats this check under
	// the lifecycle lock so removal cannot race the profile write.
	if _, exists := store.ReadMeta(name); !exists {
		return fmt.Errorf("VM %q has no readable metadata", name)
	}
	return store.CreateRobotProfile(name, profile)
}

type robotRuntimeStatus = simulator.RuntimeStatus

var robotHTTPClient = simulator.NewSandboxClient()

func readRobotStatus(ctx context.Context, port int) (robotRuntimeStatus, error) {
	return simulator.ReadStatus(ctx, robotHTTPClient, port)
}
func robotURL(port int) string             { return simulator.URL(port) }
func robotDDSIsolation(kind string) string { return simulator.DDSIsolation(kind) }

func waitForRobot(ctx context.Context, name string, port int, profile vm.RobotProfile) error {
	return simulator.WaitForRuntime(ctx, robotHTTPClient, name, port, profile)
}

func lockRobotProvision(ctx context.Context, store *vm.Store, name string) (func(), error) {
	return simulator.LockProvision(ctx, store, name)
}

var reconcileSimulatorRobotFn func(context.Context, *grpcclient.AgentConnection) error

func init() { reconcileSimulatorRobotFn = reconcileSimulatorRobot }

type robotAgentMaintenanceKey struct{}
type robotRuntimeNonInteractiveKey struct{}

// Carry the resolver's prompt policy through VM selection and connection.
// NonInteractive suppresses prompts; it does not authorize runtime updates.
func robotRuntimePromptContext(ctx context.Context, nonInteractive bool) context.Context {
	if nonInteractive {
		return context.WithValue(ctx, robotRuntimeNonInteractiveKey{}, true)
	}
	return ctx
}

// Agent repair must remain reachable when a VM's robot cannot start. The two
// agent-update commands use this private context; VM discovery, transport and
// pin verification still happen normally before reconciliation is reached.
func robotAgentMaintenanceContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, robotAgentMaintenanceKey{}, true)
}

func reconcileSimulatorRobot(ctx context.Context, conn *grpcclient.AgentConnection) error {
	if maintenance, _ := ctx.Value(robotAgentMaintenanceKey{}).(bool); maintenance {
		return nil
	}
	err := managedRobots().Reconcile(ctx, conn, false)
	var mismatch *managedvm.SourceMismatchError
	nonInteractive, _ := ctx.Value(robotRuntimeNonInteractiveKey{}).(bool)
	if !errors.As(err, &mismatch) || nonInteractive || jsonOutput || !isInteractiveTerminalFn() {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The failed reconciliation released its provisioning lock before asking.
	// Reuse the explicit update path after approval, including readiness checks.
	question := fmt.Sprintf("%s in simulator %q needs a runtime update. Rebuild it and reset its robot world now?", mismatch.RuntimeName, mismatch.Name)
	if !confirmFn(question) {
		return ErrUserCancelled
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return managedRobots().Reconcile(ctx, conn, true)
}

var robotAgentUpdateFn = performAgentUpdate

// Return the replacement connection so the app uses the updated agent and the
// caller owns its cleanup. Reconciliation releases its lock before we prompt.
func reconcileSimulatorRobotWithAgentUpdate(ctx context.Context, conn *grpcclient.AgentConnection) (*grpcclient.AgentConnection, error) {
	err := reconcileSimulatorRobotFn(ctx, conn)
	var missing *managedvm.AgentCapabilityError
	nonInteractive, _ := ctx.Value(robotRuntimeNonInteractiveKey{}).(bool)
	if !errors.As(err, &missing) || nonInteractive || jsonOutput || !isInteractiveTerminalFn() {
		return conn, err
	}
	// An update cannot turn a physical device or a different platform into a VM.
	info := missing.Info
	if !managedvm.IsVM(info) {
		return conn, err
	}
	if err := ctx.Err(); err != nil {
		return conn, err
	}
	question := fmt.Sprintf("VM %q agent %q lacks %s support. Update the agent now?", missing.Name, info.GetVersion(), missing.Runtime.Name)
	if !confirmFn(question) {
		return conn, ErrUserCancelled
	}
	if err := ctx.Err(); err != nil {
		return conn, err
	}
	sha, updateErr := robotAgentUpdateFn(ctx, conn, info.GetOs(), info.GetCpuArchitecture(), false)
	if updateErr != nil && !errors.Is(updateErr, agentupgrade.ErrUnconfirmed) {
		return conn, fmt.Errorf("updating simulator agent: %w", updateErr)
	}
	conn.Close()
	cliLogln("Waiting for simulator agent to restart...")
	// The upload acknowledgement can arrive before the old process exits.
	if err := sleepContext(ctx, agentupgrade.DefaultRestartInitialDelay); err != nil {
		return nil, err
	}
	prior := conn
	reconnect := func(ctx context.Context) (*grpcclient.AgentConnection, error) {
		return reconnectAgentAfterRestart(ctx, prior)
	}
	if conn, err = confirmAgentAfterRestart(ctx, info.GetSupervision() != nil, reconnect, sha, os.Stderr); err != nil {
		return conn, err
	}
	// Retry once, including the live capability check. A release may still lack
	// support for a robot introduced by a development CLI.
	return conn, reconcileSimulatorRobotFn(ctx, conn)
}

func deployManagedRobot(ctx context.Context, conn *grpcclient.AgentConnection, p managedvm.Project) error {
	return runWithAgent(withoutProgressHints(ctx), conn, p.Source, p.Config, runOptions{
		managedRobot: true, buildType: "docker", builder: "docker", dockerfile: "Dockerfile",
		detach: true, yes: true, restartUnlessStopped: true, env: p.Environment,
	})
}

func managedRobots() managedvm.Robots {
	return managedvm.Robots{
		Store: robotVMStore, Statuses: cliDial.VMStatuses, SandboxPort: robotSandboxPort, Client: robotHTTPClient,
		Deploy: func(ctx context.Context, conn *grpcclient.AgentConnection, p managedvm.Project) error {
			if isRobotTour(ctx) {
				cliLogln("Preparing the robot simulation. First setup can take a few minutes...")
			} else {
				cliLogln("Building and provisioning %s in %s (the first build downloads pinned assets and runtime dependencies)...", p.RuntimeName, conn.SimulatorName)
			}
			return deployManagedRobot(ctx, conn, p)
		},
		Ready: func(ctx context.Context, name, runtime, url string, restarted bool) {
			if restarted {
				cliLogln("Restarted %s in %s. Sandbox: %s", runtime, name, url)
			} else if !isRobotTour(ctx) {
				cliLogln("%s ready. Sandbox: %s", runtime, url)
				if err := browserOpen(url); err != nil {
					cliLogln("Open %s in your browser to view the sandbox (auto-open failed: %v).", url, err)
				}
			}
		},
	}
}

func robotEndpoint(ctx context.Context, name string) (*vm.Store, vm.RobotProfile, int, error) {
	return simulator.Endpoint(ctx, robotVMStore, name)
}

func newVMRobotCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "robot", Short: "Inspect and manage a simulator's virtual robot"}
	configure := &cobra.Command{
		Use:   "configure <name>",
		Short: "Attach a robot profile to an existing VM",
		Long: "Attach a Go2, G1, SO-101 or ROSMASTER R2 profile to an existing VM, pinning this CLI's robot runtime. " +
			"Existing robot profiles are never replaced.\n\n" +
			"This records the profile without booting or restarting the VM. " +
			"Run 'wendy vm robot start <name>' to build and start the robot runtime.",
		Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error { return runVMRobot(c, "configure", args[0]) },
	}
	configure.Flags().String("profile", vm.RobotKindGo2, "Robot profile: go2, g1, so101 or rosmaster-r2")
	cmd.AddCommand(configure)
	cmd.AddCommand(newVMRobotProjectCmd())
	for _, action := range []string{"status", "open", "reset", "start", "restart", "update"} {
		cmd.AddCommand(&cobra.Command{
			Use: action + " <name>", Short: map[string]string{
				"status": "Read live robot identity, health and state", "open": "Open the running robot's sandbox",
				"reset": "Reset the robot world and revoke command ownership", "start": "Start and reconcile the managed robot",
				"restart": "Restart the managed robot to recover from a runtime failure",
				"update":  "Update the profile to this CLI's embedded robot runtime",
			}[action], Args: cobra.ExactArgs(1),
			RunE: func(c *cobra.Command, args []string) error { return runVMRobot(c, action, args[0]) },
		})
	}
	return cmd
}

func runVMRobot(cmd *cobra.Command, action, name string) error {
	if err := vm.ValidName(name); err != nil {
		return err
	}
	if action == "configure" {
		kind := vm.RobotKindGo2
		if cmd.Flags().Lookup("profile") != nil {
			var err error
			kind, err = cmd.Flags().GetString("profile")
			if err != nil {
				return err
			}
		}
		if _, err := managedvm.RuntimeForKind(kind); err != nil {
			return err
		}
		return attachSimulatorProfile(name, kind)
	}
	ctx := cmd.Context()
	if action == "start" || action == "restart" || action == "update" {
		return runRobotLifecycle(ctx, action, name)
	}
	_, profile, port, err := robotEndpoint(ctx, name)
	if err != nil {
		return err
	}
	runtime, err := managedvm.RuntimeForKind(profile.Kind)
	if err != nil {
		return err
	}
	if action == "reset" {
		if err := simulator.ResetRuntime(ctx, robotHTTPClient, name, port, profile); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Reset %s; previous command owners are revoked.\n", name)
		return nil
	}
	state, err := readRobotStatus(ctx, port)
	if err != nil {
		return err
	}
	if err := state.Matches(name, profile); err != nil {
		return err
	}
	switch action {
	case "status":
		if jsonOutput {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				robotRuntimeStatus
				SandboxURL string `json:"sandbox_url"`
			}{robotRuntimeStatus: state, SandboxURL: robotURL(port)})
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s: %s, %s, healthy=%t, ready=%t, epoch=%d\nSandbox: %s\n", name, runtime.Name, state.Mode, state.Healthy, state.Ready, state.Epoch, robotURL(port))
	case "open":
		return browserOpen(robotURL(port))
	}
	return nil
}

func prepareRobotAppConfig(conn *grpcclient.AgentConnection, cfg *appconfig.AppConfig, overrides []string) (*appconfig.AppConfig, error) {
	return (projectports.Policy{Store: robotVMStore}).PrepareRobotAppConfig(conn, cfg, overrides)
}

type simulatorRobotInfo struct {
	Kind  string
	State string
	Hint  string
}

// Picker refresh only observes files, QMP listeners and HTTP health. It never
// boots a VM, repairs a port forward, provisions a runtime, or resets a world.
func readSimulatorRobots(ctx context.Context, statuses []vm.Status) map[string]simulatorRobotInfo {
	result := make(map[string]simulatorRobotInfo)
	store, err := robotVMStore()
	if err != nil {
		return result
	}
	type observation struct {
		name string
		info simulatorRobotInfo
	}
	replies := make(chan observation, len(statuses))
	count := 0
	for _, status := range statuses {
		profile, exists, err := store.ReadRobotProfile(status.Name)
		if err != nil {
			result[status.Name] = simulatorRobotInfo{Kind: "Invalid", State: "profile error", Hint: err.Error()}
			continue
		}
		if !exists {
			continue
		}
		runtime, err := managedvm.RuntimeForKind(profile.Kind)
		if err != nil {
			result[status.Name] = simulatorRobotInfo{Kind: "Invalid", State: "profile error", Hint: err.Error()}
			continue
		}
		info := simulatorRobotInfo{Kind: runtime.Name, State: "stopped", Hint: "Press s to start " + status.Name + " and its robot; then 'wendy vm robot open " + status.Name + "' opens the sandbox."}
		if !status.Running {
			result[status.Name] = info
			continue
		}
		count++
		go func() {
			probeCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			port, err := store.TCPPortMapping(probeCtx, status.Name, vm.RobotSandboxGuestPort)
			info.State = "not ready"
			if err == nil && port != 0 {
				state, err := readRobotStatus(probeCtx, port)
				if err == nil {
					err = state.Matches(status.Name, profile)
				}
				if err == nil {
					info.State = state.Mode
					if state.Ready {
						info.State = "ready"
					}
					if !state.Healthy {
						info.State = "unhealthy"
					}
					info.Hint = "Sandbox: " + robotURL(port) + "; 'wendy vm robot open " + status.Name + "' opens it; 'wendy vm robot reset " + status.Name + "' resets the world."
				} else {
					info.Hint = err.Error()
				}
			} else if err != nil {
				info.Hint = err.Error()
			}
			replies <- observation{status.Name, info}
		}()
	}
	for range count {
		item := <-replies
		result[item.name] = item.info
	}
	return result
}

func runRobotLifecycle(ctx context.Context, action, name string) error {
	service := managedvm.NewService(SimulatorAdapters())
	service.Robots = managedRobots()
	switch action {
	case "restart":
		return service.RestartRuntime(ctx, name)
	case "update":
		return service.UpdateRuntime(ctx, name)
	case "start":
		if _, err := service.VerifySource(name, true); err != nil {
			return err
		}
		picked, err := connectSimulatorChoice(ctx, &simulatorChoice{Name: name}, true)
		if err != nil {
			return err
		}
		picked.Close()
		return nil
	default:
		return fmt.Errorf("unsupported simulator lifecycle operation")
	}
}
