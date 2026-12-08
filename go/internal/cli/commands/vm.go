package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	wendymcp "github.com/wendylabsinc/wendy/go/internal/cli/mcp"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/cli/vm"
)

func newVMCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "vm",
		Short: "Run local WendyOS and Wendy Lite simulators",
		// Hidden because the simulator is meant to be reached through
		// `wendy run`'s Simulator tab or --device sim, not administered by
		// hand. The subcommands stay for debugging a VM that misbehaves.
		Hidden: true,
		Long: "Run a WendyOS ARM64 virtual machine on this computer, so you can " +
			"develop and evaluate WendyOS without a Jetson or Raspberry Pi.\n\n" +
			"Requires QEMU (" + qemuInstallHint() + "). When it is missing, Wendy " +
			"offers to install it with Homebrew, WinGet, apt-get, or dnf.",
	}
	cmd.PersistentFlags().BoolVarP(&vmAssumeYes, "yes", "y", false,
		"Accept prompts, including installing QEMU when it is missing (Linux still asks before running sudo)")
	cmd.AddCommand(newVMCreateCmd(), newVMStartCmd(), newVMStopCmd(),
		newVMLogsCmd(), newVMListCmd(), newVMRemoveCmd(), newVMRobotCmd(), newVMSerialCmd())
	return cmd
}

func newVMCreateCmd() *cobra.Command {
	var image, version, profile, arch string
	var diskGiB, prNumber int
	var nightly, fromSource bool

	cmd := &cobra.Command{
		Use:   "create [name]",
		Short: "Create a VM, downloading the WendyOS image if needed",
		Long: "Create a VM, downloading the WendyOS image if needed. The wendy-lite and " +
			"wendy-lite-native profiles download ESP32-C6 firmware by default. Use --from-source to build locally, " +
			"as wendy install --device-type esp32 does.\n\n" +
			"In an interactive terminal, prompts for the VM name and simulator profile " +
			"when omitted. Pass a name and --profile to skip the prompts. " +
			"With --yes or without an interactive terminal, a name is required " +
			"and the profile defaults to generic.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, selectedProfile, err := resolveVMCreateInputs(args, profile, cmd.Flags().Changed("profile"))
			if err != nil {
				return err
			}
			if fromSource && !vm.IsLiteProfile(selectedProfile) {
				return fmt.Errorf("--from-source requires a Wendy Lite profile")
			}
			if vm.IsLiteProfile(selectedProfile) {
				if cmd.Flags().Changed("arch") {
					return fmt.Errorf("--arch applies to WendyOS simulators; %s runs ESP32-C6 firmware", selectedProfile)
				}
				if prNumber != 0 || cmd.Flags().Changed("disk") {
					return fmt.Errorf("%s does not use --pr or --disk; it builds Wendy Lite for ESP32-C6, or takes a merged ESP32-C6 --image", selectedProfile)
				}
				if nightly && version != "" {
					return fmt.Errorf("--nightly and --version cannot be combined")
				}
				if image != "" && (nightly || version != "") {
					return fmt.Errorf("--image cannot be combined with --nightly or --version")
				}
				store, err := vm.NewStore()
				if err != nil {
					return err
				}
				info, err := createLiteSimulator(cmd.Context(), store, wendymcp.SimulatorCreateOptions{Name: name, Profile: selectedProfile, Image: image, Version: version, Nightly: nightly, FromSource: fromSource})
				if err == nil {
					fmt.Fprintf(cmd.OutOrStdout(), "Created Wendy Lite simulator %q. Connect with --device %s.\n", name, info.Device)
				}
				return err
			}
			if err := runVMCreate(cmd, name, image, version, diskGiB, nightly, prNumber, arch); err != nil {
				return err
			}
			return attachSimulatorProfile(name, selectedProfile)
		},
	}
	cmd.Flags().BoolVar(&fromSource, "from-source", false, "Build Wendy Lite firmware locally with the configurator")
	cmd.Flags().StringVar(&image, "image", "", "Local WendyOS disk image or merged ESP32-C6 firmware for wendy-lite or wendy-lite-native")
	cmd.Flags().StringVar(&version, "version", "", "Version to download, or Wendy Lite ref with --from-source (default: latest release)")
	cmd.Flags().BoolVar(&nightly, "nightly", false, "Use nightly/prerelease builds")
	cmd.Flags().IntVar(&prNumber, "pr", 0, "Create from a pull request's build, so a change can be tried before it merges")
	cmd.Flags().IntVar(&diskGiB, "disk", 16, "Disk size in GiB (the image is grown to this size)")
	cmd.Flags().StringVar(&arch, "arch", "", "Guest architecture: arm64 or amd64 (default: this computer's default; a local --image is treated as arm64)")
	cmd.Flags().StringVar(&profile, "profile", "generic", "Simulator profile: generic, go2, g1, so101, rosmaster-r2, wendy-lite or wendy-lite-native (provisioned on first connection)")
	return cmd
}

// resolveVMCreateInputs prompts only for unanswered fields. Scripts retain the
// generic profile default and must supply a name explicitly.
func resolveVMCreateInputs(args []string, profile string, profileSet bool) (string, string, error) {
	if err := validateSimulatorProfile(profile); err != nil {
		return "", "", err
	}
	interactive := !jsonOutput && !vmAssumeYes && isInteractiveTerminalFn()
	var name string
	if len(args) > 0 {
		name = args[0]
	} else {
		if !interactive {
			return "", "", fmt.Errorf("no VM name specified; pass the VM name with 'wendy vm create <name>' or run interactively without --yes or --json")
		}
		var err error
		name, err = promptVMCreateNameFn()
		if errors.Is(err, tui.ErrCancelled) {
			return "", "", ErrUserCancelled
		}
		if err != nil {
			return "", "", err
		}
	}
	if err := vm.ValidName(name); err != nil {
		return "", "", err
	}
	if interactive && !profileSet {
		var err error
		profile, err = pickSimulatorProfileFn()
		if err != nil {
			return "", "", err
		}
		if err := validateSimulatorProfile(profile); err != nil {
			return "", "", err
		}
	}
	return name, profile, nil
}

var promptVMCreateNameFn = func() (string, error) {
	store, err := vm.NewStore()
	if err != nil {
		return "", err
	}
	return tui.PromptText("VM name", "1-32 lowercase letters, digits or dashes", store.CheckCreatable)
}

// runVMCreate provisions a VM from a local image when one is named, and from the
// published image otherwise.
func runVMCreate(cmd *cobra.Command, name, image, version string, diskGiB int, nightly bool, pr int, archFlag string) error {
	return createVMContext(cmd.Context(), cmd.OutOrStdout(), name, image, version, diskGiB, nightly, pr, archFlag)
}

// createVM provisions a VM, writing progress to out. Split from the cobra
// command so the simulator picker can provision one without a *cobra.Command.
func createVM(out io.Writer, name, image, version string, diskGiB int, nightly bool, pr int, archFlag string) error {
	return createVMContext(context.Background(), out, name, image, version, diskGiB, nightly, pr, archFlag)
}

// resolveCreateArch is the guest architecture a new simulator gets: the flag
// when given, ARM64 for a local image without it (existing scripts pass ARM64
// images), and this host's default otherwise. Native Windows runs only the
// ARM64 guest.
func resolveCreateArch(flag, image, goos string) (vm.Arch, error) {
	arch := defaultGuestArchFn()
	switch {
	case flag != "":
		parsed, err := vm.ParseArch(flag)
		if err != nil {
			return "", err
		}
		arch = parsed
	case image != "":
		arch = vm.ArchARM64
	}
	if arch == vm.ArchAMD64 && goos == "windows" {
		return "", errors.New("--arch amd64 is not available on native Windows: the simulator there runs the ARM64 guest")
	}
	return arch, nil
}

func createVMContext(ctx context.Context, out io.Writer, name, image, version string, diskGiB int, nightly bool, pr int, archFlag string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	arch, err := resolveCreateArch(archFlag, image, runtime.GOOS)
	if err != nil {
		return err
	}
	if image != "" && (version != "" || nightly || pr > 0) {
		return fmt.Errorf("--image cannot be combined with --version, --nightly or --pr: a local image is already a specific build")
	}
	if pr > 0 && (version != "" || nightly) {
		return fmt.Errorf("--pr cannot be combined with --version or --nightly: a pull request publishes exactly one build")
	}
	store, err := vm.NewStore()
	if err != nil {
		return err
	}
	// Before the download: fetching gigabytes only to reject the name is a long
	// wait for an error knowable up front.
	if err := store.CheckCreatable(name); err != nil {
		return err
	}
	// An x86-64 image booted as ARM64 hangs in firmware without an error.
	if image != "" && archFlag == "" {
		fmt.Fprintln(out, "Treating the local image as ARM64; pass --arch amd64 for an x86-64 image.")
	}
	diskBytes, err := vmDiskBytes(diskGiB)
	if err != nil {
		return err
	}
	reportVMStorage(out, store.DiskPath(name), diskBytes)

	if pr > 0 {
		// Booting an image is running it. A PR build comes from a contributor
		// branch, so this is the one place the CLI runs code that has not been
		// through review -- say so rather than let --pr look like --nightly.
		cliLogln("Warning: PR %d's image is built from an unmerged branch. "+
			"Only boot it if you trust that branch's contents.", pr)
	}
	path, resolvedVersion := image, ""
	if path == "" {
		var cleanup func()
		if path, resolvedVersion, cleanup, err = fetchPublishedVMImageContext(ctx, arch, version, nightly, pr); err != nil {
			return err
		}
		defer cleanup()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Published images and cached copies are compressed; sniff rather than trust
	// the extension, exactly as os install does for the same artifacts.
	stream, err := openLocalImageStream(path)
	if err != nil {
		return err
	}
	defer stream.Close()
	if err := checkVMImageSpace(store.DiskPath(name), stream.uncompressedSize); err != nil {
		return err
	}

	meta := vm.Meta{Arch: arch, ImageVersion: resolvedVersion, ImageSource: vmImageSource(image, nightly, pr)}
	if err := store.CreateFromContext(ctx, name, stream, stream.uncompressedSize, diskBytes, meta); err != nil {
		return vmStorageError(err, store.DiskPath(name), stream.uncompressedSize, diskBytes)
	}
	fmt.Fprintf(out, "Created VM %q. Start it with 'wendy vm start %s'.\n", name, name)
	return nil
}

func newVMStartCmd() *cobra.Command {
	var o vmStartOptions

	cmd := &cobra.Command{
		Use:   "start [name]",
		Short: "Start a VM and attach to its console",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := resolveVMName(args, "start")
			if err != nil {
				return err
			}
			o.autoPort = !cmd.Flags().Changed("port")
			return runVMStart(cmd, name, o)
		},
	}
	cmd.Flags().StringVar(&o.netMode, "net", string(vm.NetUser),
		"Networking: 'user' forwards the agent port and needs no setup, but "+
			"'wendy discover' cannot see the VM; 'shared' puts it on a host-visible "+
			"network so discover works (needs socket_vmnet)")
	cmd.Flags().IntVar(&o.hostPort, "port", vm.DefaultAgentPort,
		"Host port to forward to the guest agent's 50051. Without it the VM "+
			"reuses its last port, or the first free one from the default")
	cmd.Flags().IntVar(&o.memoryMiB, "memory", vm.DefaultMemoryMiB, "Guest memory in MiB")
	cmd.Flags().IntVar(&o.cpus, "cpus", vm.DefaultCPUs, "Guest CPU count")
	cmd.Flags().BoolVarP(&o.detach, "detach", "d", false,
		"Run the VM in the background instead of attaching to its console")
	return cmd
}

// vmStartOptions are the knobs both start paths share.
type vmStartOptions struct {
	netMode   string
	hostPort  int
	memoryMiB int
	cpus      int
	detach    bool

	// autoPort is set when `wendy vm start` was not given --port: the start
	// then picks the port itself instead of failing on a busy hostPort.
	autoPort bool
}

// vmStartHostPort picks the host port for a start without --port, the way
// ensureSimulatorRunning does: the VM's sticky port first, so its address
// survives a restart and a VM that --device vm:<name> moved off a busy 50051
// stays moved, then the next free span. preferred is where the search began.
// Shared networking forwards nothing, so it picks nothing and returns 0.
func vmStartHostPort(store *vm.Store, name, netMode string) (preferred, port int, err error) {
	if mode, err := vm.ParseNetMode(netMode); err != nil || mode != vm.NetUser {
		// resolveVMSpec reports a bad mode.
		return 0, 0, nil
	}
	preferred = vm.DefaultAgentPort
	if vm.ValidName(name) == nil {
		if meta, ok := store.ReadMeta(name); ok && meta.AgentPort != 0 {
			preferred = meta.AgentPort
		}
	}
	port, err = vm.PickHostPort(preferred, simulatorPortSearchTries)
	return preferred, port, err
}

// resolveVMSpec turns the host's capabilities and the caller's flags into a
// launchable Spec. Shared by the foreground and detached paths so the two can
// never diverge on acceleration, firmware or networking.
func resolveVMSpec(name string, o vmStartOptions) (vm.Spec, *vm.Store, error) {
	if err := vm.ValidName(name); err != nil {
		return vm.Spec{}, nil, err
	}
	netMode, err := vm.ParseNetMode(o.netMode)
	if err != nil {
		return vm.Spec{}, nil, err
	}
	store, err := vm.NewStore()
	if err != nil {
		return vm.Spec{}, nil, err
	}
	if _, err := os.Stat(store.DiskPath(name)); err != nil {
		return vm.Spec{}, nil, fmt.Errorf("no VM named %q; create one with 'wendy vm create %s'", name, name)
	}
	meta, metaOK := store.ReadMeta(name)
	if metaOK && vm.IsLiteProfile(meta.Profile) {
		emulator, err := ensureESPEmulator(context.Background())
		if err != nil {
			return vm.Spec{}, nil, err
		}
		spec := vm.Spec{ESPEmulatorPath: emulator, Name: name, DiskPath: store.DiskPath(name), Profile: meta.Profile, Net: vm.NetConfig{Mode: netMode, AgentPort: o.hostPort}}
		if _, err := spec.Args(); err != nil {
			return vm.Spec{}, nil, err
		}
		if err := vm.CheckHostPort(o.hostPort); err != nil {
			return vm.Spec{}, nil, err
		}
		return spec, store, nil
	}
	// A value this CLI does not know (a newer CLI, a hand edit) is never
	// booted as ARM64: the guest would hang in firmware.
	if !meta.Arch.Valid() {
		return vm.Spec{}, nil, fmt.Errorf("VM %q records guest architecture %q, which this version of wendy cannot run; update wendy or recreate the VM", name, meta.Arch)
	}
	arch := meta.GuestArch()
	if err := ensureQEMUFn(context.Background(), arch); err != nil {
		return vm.Spec{}, nil, err
	}
	accel := vm.AccelFor(arch, runtime.GOOS, runtime.GOARCH)
	if err := checkEmulatedGuestFn(arch, accel, runtime.GOOS); err != nil {
		return vm.Spec{}, nil, err
	}

	brew := vm.BrewPrefix()
	firmware, err := ensureQEMUFirmwareForHostOS(context.Background(), arch, runtime.GOOS, brew)
	if err != nil {
		return vm.Spec{}, nil, err
	}

	mac, err := store.MACAddress(name)
	if err != nil {
		return vm.Spec{}, nil, err
	}
	net := vm.NetConfig{Mode: netMode, MAC: mac}
	if net.Mode == vm.NetShared {
		socket, err := ensureSocketVMNet(context.Background(), runtime.GOOS, brew)
		if err != nil {
			return vm.Spec{}, nil, err
		}
		net.SocketPath = socket
	} else {
		// Only user mode forwards a port. Leaving AgentPort zero in shared mode
		// keeps a loopback address that nothing listens on out of the run
		// record, and so out of `vm list`, discovery and the simulator picker.
		if err := vm.CheckHostPort(o.hostPort); err != nil {
			return vm.Spec{}, nil, err
		}
		net.AgentPort = o.hostPort
		// Keep the conventional port when available. Deployment resolves the
		// VM's actual registry forward through QMP and allocates another port
		// when 5000 belongs to another VM or host process.
		if err := vm.CheckHostPort(vm.DeviceRegistryPort); err == nil {
			net.RegistryPort = vm.DeviceRegistryPort
		}
	}

	return vm.Spec{
		Name:                 name,
		Arch:                 arch,
		DiskPath:             store.DiskPath(name),
		FirmwareCode:         firmware.Code,
		FirmwareVars:         store.VarsPath(name),
		FirmwareVarsTemplate: firmware.VarsTemplate,
		MemoryMiB:            o.memoryMiB,
		CPUs:                 o.cpus,
		Accel:                accel,
		Net:                  net,
	}, store, nil
}

// checkEmulatedGuestFn refuses an x86-64 guest that would run emulated on an
// emulator too old for it; a seam so tests need no QEMU.
var checkEmulatedGuestFn = vm.CheckEmulatedGuest

// vmStartLine is the foreground start's first line: the guest, how it runs
// and how it is networked.
func vmStartLine(name string, spec vm.Spec) string {
	return fmt.Sprintf("Starting %s (%s guest, %s acceleration, %s networking).", name, spec.Arch.Label(), spec.Accel, spec.Net.Mode)
}

// runVMStart boots a VM, either attached to this terminal or in the background.
func runVMStart(cmd *cobra.Command, name string, o vmStartOptions) error {
	preferred := 0
	var spec vm.Spec
	var store *vm.Store
	var err error
	if o.autoPort {
		// Something else on the host often holds 50051 (Multipass's daemon
		// does). Move past it, as --device vm:<name> already does, rather than
		// send the user off to pick a port by hand.
		if store, err = vm.NewStore(); err == nil {
			var port int
			if preferred, port, err = vmStartHostPort(store, name, o.netMode); err == nil && port != 0 {
				// The busy port may be this VM's own: a running VM holds its
				// forward. Moving past it would print a new address for a
				// start that then fails on the run lock, so ask now -- the
				// port check would have failed the start here before.
				if port != preferred && vmIsRunning(name) {
					return vmAlreadyRunningError(name)
				}
				o.hostPort = port
			}
		}
	}
	if err == nil {
		spec, store, err = resolveVMSpec(name, o)
	}
	if err != nil {
		// A running VM still holds its forwarded port, so the port check fires
		// first and blames the port for what is really "already running". Asked
		// only once the start has failed anyway: a liveness probe on the happy
		// path would turn a transient reading into a start that silently does
		// nothing.
		if vmIsRunning(name) {
			return vmAlreadyRunningError(name)
		}
		return err
	}
	out := cmd.OutOrStdout()

	if o.detach {
		st, err := store.StartDetached(spec)
		if err != nil {
			if errors.Is(err, vm.ErrAlreadyRunning) {
				fmt.Fprintf(out, "VM %q is already running.\n", name)
				return nil
			}
			return err
		}
		// StartDetached returns as soon as QEMU is spawned. One that rejects its
		// arguments or firmware is gone milliseconds later, and reporting
		// success then sends the user off to debug a VM that never existed.
		if err := confirmVMSurvivedStartup(store, name); err != nil {
			return err
		}
		recordVMStartPort(store, name, spec, o)
		fmt.Fprintf(out, "Started %s in the background (pid %d).\n", name, st.PID)
		vmPrintPortMove(out, spec, o, preferred)
		if vm.IsLiteProfile(spec.Profile) {
			fmt.Fprintf(out, "Reach it with 'wendy --device vm:%s device info'. Firmware uses a private virtual Wi-Fi network.\n", name)
		} else {
			vmPrintReachability(out, name, spec.Net, spec.Net.AgentPort)
		}
		fmt.Fprintf(out, "Console: 'wendy vm logs %s'. Stop it with 'wendy vm stop %s'.\n", name, name)
		return nil
	}

	if vm.IsLiteProfile(spec.Profile) {
		fmt.Fprintf(out, "Starting %s (%s acceleration, %s networking).\n", name, spec.Accel, spec.Net.Mode)
	} else {
		fmt.Fprintln(out, vmStartLine(name, spec))
	}
	vmPrintPortMove(out, spec, o, preferred)
	vmPrintReachability(out, name, spec.Net, spec.Net.AgentPort)
	fmt.Fprintln(out, "Press Ctrl-A then X to power it off.")

	// Before the boot, not after it: RunForeground returns only when the guest
	// powers off, and a terminal closed on the console never gets that far. A
	// pick that moved has already ruled out this VM running elsewhere, and one
	// that did not records the port the VM preferred anyway.
	recordVMStartPort(store, name, spec, o)
	// Hand the terminal to QEMU: the guest console is the point of `vm start`.
	err = store.RunForeground(cmd.Context(), spec, os.Stdin, out, cmd.ErrOrStderr())
	if errors.Is(err, vm.ErrAlreadyRunning) {
		return vmAlreadyRunningError(name)
	}
	return err
}

// vmIsRunning reports whether name is running, as far as its run lock says.
// An unreadable store counts as not running: the caller's own error is the
// better one to show.
func vmIsRunning(name string) bool {
	st, err := vmStatusFn(name)
	return err == nil && st.Running
}

func vmAlreadyRunningError(name string) error {
	return fmt.Errorf("VM %q is already running; reach it with 'wendy vm logs %s' or stop it first", name, name)
}

// recordVMStartPort makes a port this start picked sticky, as
// ensureSimulatorRunning does, so --device vm:<name> and the next start reuse
// it. An explicit --port is left as a one-off. Best-effort: a VM whose record
// cannot be updated still started.
func recordVMStartPort(store *vm.Store, name string, spec vm.Spec, o vmStartOptions) {
	if o.autoPort && spec.Net.AgentPort != 0 {
		_ = store.RecordAgentPort(name, spec.Net.AgentPort)
	}
}

// vmPrintPortMove says when the start moved off the port it would have used,
// so the new address is not a surprise.
func vmPrintPortMove(out io.Writer, spec vm.Spec, o vmStartOptions, preferred int) {
	if o.autoPort && preferred != 0 && spec.Net.AgentPort != 0 && spec.Net.AgentPort != preferred {
		fmt.Fprintf(out, "Port %d is in use; forwarding the agent from 127.0.0.1:%d instead.\n", preferred, spec.Net.AgentPort)
	}
}

// vmStartupSettleTime is how long a detached start waits before believing the
// emulator is up. QEMU rejects a bad spec and exits well inside this.
const vmStartupSettleTime = 400 * time.Millisecond

// confirmVMSurvivedStartup reports an emulator that exited immediately after
// launch, quoting the console so the reason is in the error rather than in a
// log the user has not thought to read yet.
func confirmVMSurvivedStartup(store *vm.Store, name string) error {
	time.Sleep(vmStartupSettleTime)
	st, err := store.Status(name)
	if err != nil || st.Running {
		return nil
	}
	return fmt.Errorf("VM %q exited immediately after starting%s", name, vmConsoleTail(name))
}

// vmConsoleTail returns the last few console lines, to append to a boot
// failure. Best-effort: a missing log just means there is nothing to add.
func vmConsoleTail(name string) string {
	store, err := vm.NewStore()
	if err != nil {
		return ""
	}
	data, err := readFileTail(store.LogPath(name), consoleTailBytes)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > vmConsoleTailLines {
		lines = lines[len(lines)-vmConsoleTailLines:]
	}
	for i, l := range lines {
		lines[i] = sanitizeConsoleLine(l)
	}
	return fmt.Sprintf("\nlast console output (%s):\n  %s",
		store.LogPath(name), strings.Join(lines, "\n  "))
}

// readFileTail returns at most n bytes from the end of path.
func readFileTail(path string, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > n {
		if _, err := f.Seek(-n, io.SeekEnd); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(io.LimitReader(f, n))
}

// sanitizeConsoleLine strips control characters before guest output reaches the
// terminal. The console is whatever the guest chose to print, and an escape
// sequence in it would otherwise be executed by the user's terminal rather than
// shown -- repositioning the cursor or rewriting what is already on screen.
func sanitizeConsoleLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' {
			return r
		}
		// C0 and C1 both: 0x9b and 0x9d are the 8-bit CSI and OSC introducers,
		// so stripping only the 7-bit ESC form leaves the same door open.
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return -1
		}
		return r
	}, s)
}

// consoleTailBytes bounds the read. A console log grows for the life of the VM,
// and only the last few lines are ever shown.
const consoleTailBytes = 8 << 10

const vmConsoleTailLines = 15

// vmPrintReachability says how to reach the guest, which differs by net mode.
// A user-mode VM is named by its alias, not its forwarded port: vm:<name>
// follows the VM if the port moves, and keeps its identity pin apart from every
// other loopback target.
func vmPrintReachability(out io.Writer, name string, net vm.NetConfig, hostPort int) {
	if net.SupportsDiscovery() {
		fmt.Fprintln(out, "Once it boots, find it with 'wendy discover'.")
		return
	}
	fmt.Fprintf(out, "Once it boots, reach it with 'wendy --device %s%s device info' (its agent is forwarded to 127.0.0.1:%d), "+
		"or pick it from the Simulator tab of 'wendy discover'.\n", vmDeviceIDPrefix, name, hostPort)
	fmt.Fprintln(out, "It is not on your network, though: nothing else can reach a user-mode VM. "+
		"Use --net shared for that.")
}

// ensureQEMUFn resolves the emulator, prompting to install it where that is
// possible. A package var so both start paths share one message and tests can
// describe a host without QEMU.
var ensureQEMUFn = func(ctx context.Context, arch vm.Arch) error {
	return ensureQEMUForHostOS(ctx, arch, runtime.GOOS)
}

// findQEMUFn resolves the emulator binary; indirected so tests can describe
// a host that does not have it.
var findQEMUFn = vm.FindQEMU

func newVMListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List local VMs",
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := vm.NewStore()
			if err != nil {
				return err
			}
			statuses, err := store.Statuses()
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(vmListJSON(statuses))
			}
			if len(statuses) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No VMs. Create one with 'wendy vm create <name>'.")
				return nil
			}
			return writeVMListTable(cmd.OutOrStdout(), statuses)
		},
	}
}

// writeVMListTable prints the human-readable VM list.
func writeVMListTable(out io.Writer, statuses []vm.Status) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSTATE\tARCH\tADDRESS\tVERSION")
	for _, st := range statuses {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n",
			st.Name, vmStateLabel(st), firstNonEmpty(vmListArch(st), "-"),
			firstNonEmpty(vmAddress(st), "-"), firstNonEmpty(st.Meta.ImageVersion, "-"))
	}
	return w.Flush()
}

// vmListArch is a WendyOS VM's guest architecture; Wendy Lite VMs run
// ESP32-C6 firmware and have none.
func vmListArch(st vm.Status) string {
	if vm.IsLiteProfile(st.Meta.Profile) {
		return ""
	}
	return string(st.Meta.GuestArch())
}

// vmStateLabel distinguishes a VM that is booting from one that is up: the run
// lock is taken before the emulator has a pid, and a reader must not mistake
// that window for a stale record.
func vmStateLabel(st vm.Status) string {
	switch {
	case !st.Running:
		return "stopped"
	case st.State.PID == 0:
		return "starting"
	default:
		return "running"
	}
}

// vmAddress is where the guest agent answers, which only user-mode VMs forward.
// vmAddress returns the forwarded agent address, or empty when the VM has
// none. Empty rather than a display dash: both callers that treat it as data
// had to recognise and undo the dash first.
func vmAddress(st vm.Status) string {
	if !st.Running || st.State.AgentPort == 0 {
		return ""
	}
	return fmt.Sprintf("127.0.0.1:%d", st.State.AgentPort)
}

type vmListEntry struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Arch    string `json:"arch,omitempty"`
	Address string `json:"address,omitempty"`
	Version string `json:"version,omitempty"`
	Source  string `json:"source,omitempty"`
	PID     int    `json:"pid,omitempty"`
}

func vmListJSON(statuses []vm.Status) []vmListEntry {
	out := make([]vmListEntry, 0, len(statuses))
	for _, st := range statuses {
		e := vmListEntry{
			Name:    st.Name,
			State:   vmStateLabel(st),
			Arch:    vmListArch(st),
			Version: st.Meta.ImageVersion,
			Source:  st.Meta.ImageSource,
			PID:     st.State.PID,
		}
		if addr := vmAddress(st); addr != "" {
			e.Address = addr
		}
		out = append(out, e)
	}
	return out
}

func newVMStopCmd() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "stop [name]",
		Short: "Stop a VM running in the background",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := resolveVMName(args, "stop")
			if err != nil {
				return err
			}
			return runVMStop(cmd, name, force)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Kill the VM instead of asking it to power off")
	return cmd
}

// vmStopGrace is how long a stop waits for the guest to power off. It covers
// systemd's slowest ordinary power-off: up to 90 s for a service that does not
// stop (DefaultTimeoutStopSec), up to 90 s more for processes still running at
// the final kill, then unmounting and flushing. A guest whose agent predates
// the prompt host-shutdown path takes about 3.5 minutes with apps running, and
// the previous 2-minute wait reported that ordinary shutdown as a failure.
// Running out never kills the guest: cutting power takes an explicit --force.
const vmStopGrace = 5 * time.Minute

// stopVMFn asks a VM to shut down and waits up to grace for it to power off.
// A seam, like vmStatusFn: without it the stop paths can only be reached with
// a real emulator.
var stopVMFn = func(ctx context.Context, name string, force bool, grace time.Duration) error {
	store, err := vm.NewStore()
	if err != nil {
		return err
	}
	return store.StopContext(ctx, name, force, grace)
}

func runVMStop(cmd *cobra.Command, name string, force bool) error {
	st, err := vmStatusFn(name)
	if err != nil {
		return err
	}
	if !st.Exists {
		return fmt.Errorf("no VM named %q", name)
	}
	if !st.Running {
		fmt.Fprintf(cmd.OutOrStdout(), "VM %q is not running.\n", name)
		return nil
	}
	// The guest stops its apps and services before it powers off, which can
	// take a while. Say what the command is waiting for, on stderr so stdout
	// keeps only the result. Not for a VM that is still starting: the stop
	// refuses that at once.
	if !force && st.State.PID != 0 {
		fmt.Fprintf(cmd.ErrOrStderr(), "Shutting down VM %q; waiting for it to power off...\n", name)
	}
	// Store.Stop makes the "still starting" refusal itself, so that `vm rm
	// --force` gets it too rather than only this command.
	if err := stopVMFn(cmd.Context(), name, force, vmStopGrace); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Stopped VM %q.\n", name)
	return nil
}

func newVMLogsCmd() *cobra.Command {
	var follow bool
	cmd := &cobra.Command{
		Use:   "logs [name]",
		Short: "Show a backgrounded VM's console output",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := resolveVMName(args, "show logs for")
			if err != nil {
				return err
			}
			store, err := vm.NewStore()
			if err != nil {
				return err
			}
			if err := vm.ValidName(name); err != nil {
				return err
			}
			return streamFile(cmd.Context(), cmd.OutOrStdout(), store.LogPath(name), follow)
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Keep printing as the guest writes")
	return cmd
}

// streamFile copies path to out, optionally waiting for more. Written against
// the file rather than tailing a pipe because a detached VM's console is a
// plain file that outlives any particular CLI invocation.
func streamFile(ctx context.Context, out io.Writer, path string, follow bool) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("no console log yet; start the VM with 'wendy vm start -d'")
		}
		return err
	}
	// Closes whichever handle is current: a rotation below replaces f, and a
	// plain `defer f.Close()` would bind the original -- double-closing it and
	// leaking the replacement.
	defer func() { f.Close() }()

	for {
		if _, err := io.Copy(out, f); err != nil {
			return err
		}
		if !follow {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(300 * time.Millisecond):
		}
		// A restart renames console.log to console.log.prev and starts a new
		// one. Following the inode we opened would tail the file nobody writes
		// to any more, which looks exactly like a VM that stopped logging.
		if next, err := reopenIfReplaced(f, path); err == nil && next != nil {
			f.Close()
			f = next
		}
	}
}

// reopenIfReplaced returns a handle on path when it is no longer the file f
// refers to, or nil when it is unchanged or momentarily absent.
func reopenIfReplaced(f *os.File, path string) (*os.File, error) {
	open, err := f.Stat()
	if err != nil {
		return nil, err
	}
	onDisk, err := os.Stat(path)
	if err != nil || os.SameFile(open, onDisk) {
		return nil, err
	}
	return os.Open(path)
}

func newVMRemoveCmd() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:     "rm [name]",
		Short:   "Delete a VM and its disk",
		Args:    cobra.MaximumNArgs(1),
		Aliases: []string{"remove"},
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := resolveVMName(args, "remove")
			if err != nil {
				return err
			}
			store, err := vm.NewStore()
			if err != nil {
				return err
			}
			st, err := store.Status(name)
			if err != nil {
				return err
			}
			// Store.Remove refuses a running VM on its own; stopping first is
			// what --force means, and turns its lock error into a clear one.
			if st.Running {
				if !force {
					return fmt.Errorf("VM %q is running; stop it first or pass --force", name)
				}
				if err := store.Stop(name, true, vmStopGrace); err != nil {
					return err
				}
			}
			if err := store.Remove(name); err != nil {
				if errors.Is(err, vm.ErrAlreadyRunning) {
					return fmt.Errorf("VM %q started while it was being removed; stop it and retry", name)
				}
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Deleted VM %q.\n", name)
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Stop the VM first if it is running")
	return cmd
}

// resolveVMName keeps explicitly named invocations scriptable and opens the
// picker only when a person omitted the name in an interactive terminal.
func resolveVMName(args []string, action string) (string, error) {
	if len(args) == 1 {
		return args[0], nil
	}
	if jsonOutput || !isInteractiveTerminalFn() {
		return "", fmt.Errorf("no VM name specified; run in an interactive terminal or pass the VM name as an argument")
	}
	return pickVMNameFn(action)
}

// pickVMNameFn is a seam for command tests: a real picker owns the process TTY
// and cannot be driven through cobra's in-memory input and output buffers.
var pickVMNameFn = pickVMName

func pickVMName(action string) (string, error) {
	statuses, err := vmStatusesFn()
	if err != nil {
		return "", err
	}
	if len(statuses) == 0 {
		return "", fmt.Errorf("no VMs found; create one with 'wendy vm create <name>'")
	}

	items := make([]tui.PickerItem, 0, len(statuses))
	for _, st := range statuses {
		items = append(items, tui.PickerItem{
			Name:      st.Name,
			Type:      vmStateLabel(st),
			Address:   vmAddress(st),
			OSVersion: st.Meta.ImageVersion,
			Value:     st.Name,
		})
	}

	return pickFromItemsWithColumns("Select a VM to "+action, items, simulatorPickerColumns())
}

// The VM's manifest key is its WENDYOS_BOARD_ID (vm.Arch.BoardID), the same
// string the image bakes into /etc/wendyos/device-type. Every board is keyed
// that way, so it is not a name to choose freely.
const vmStorageKey = "disk"

// fetchPublishedVMImage resolves the published VM image, downloading it if the
// cache does not already hold it. It returns the local path and the version tag
// it resolved to, which the caller records so a stopped VM still knows what it
// is running.
func fetchPublishedVMImage(arch vm.Arch, version string, nightly bool, pr int) (string, string, func(), error) {
	return fetchPublishedVMImageContext(context.Background(), arch, version, nightly, pr)
}

func fetchPublishedVMImageContext(ctx context.Context, arch vm.Arch, version string, nightly bool, pr int) (string, string, func(), error) {
	board := arch.BoardID()
	fetchMain := func() (*mainManifest, error) { return fetchMainManifestContext(ctx) }
	if pr > 0 {
		fetchMain = func() (*mainManifest, error) { return fetchPRMainManifestContext(ctx, pr) }
	}
	mm, err := fetchMain()
	if err != nil {
		return "", "", nil, err
	}
	dev, ok := mm.Devices[board]
	if !ok {
		if pr > 0 {
			return "", "", nil, fmt.Errorf("PR %d published no %s image; check the build finished for that device", pr, board)
		}
		return "", "", nil, fmt.Errorf("no published %s image yet; build one and pass --image", board)
	}

	// PR entries are always published as nightlies, so their tag lives in
	// LatestNightly.
	ver := version
	if pr > 0 {
		ver = prDeviceVersion(dev)
	} else if ver == "" {
		ver = dev.Latest
		if nightly && dev.LatestNightly != "" {
			ver = dev.LatestNightly
		}
	}
	if ver == "" {
		return "", "", nil, fmt.Errorf("no %s release published yet; retry with --nightly, or build one and pass --image", board)
	}

	dm, err := fetchDeviceManifestContext(ctx, dev.ManifestPath)
	if err != nil {
		return "", "", nil, err
	}
	info, err := getImageInfo(dm, ver, vmStorageKey)
	if err != nil {
		return "", "", nil, err
	}

	path, cleanup, err := resolveVMImageContext(ctx, info)
	return path, ver, cleanup, err
}

// vmImageSource names where a VM's image came from, for the record kept beside
// the disk. Only the channel, not the URL: a PR or nightly build is replaced in
// place, so a stored URL would outlive the bytes it named.
func vmImageSource(image string, nightly bool, pr int) string {
	switch {
	case image != "":
		return "local"
	case pr > 0:
		return fmt.Sprintf("pr/%d", pr)
	case nightly:
		return "nightly"
	default:
		return "release"
	}
}
