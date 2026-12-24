package managedvm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"

	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

// ErrUnavailable prevents fallback to an unrelated cloud device.
var ErrUnavailable = errors.New("simulator unavailable")

// Launcher resolves emulator dependencies for both foreground and detached boots.
// CLI launchers can offer to install missing tools. Apps only inspect the host.
type Launcher struct {
	DetachSupported func() bool
	ESPEmulator     func(context.Context) (string, error)
	QEMU            func(context.Context, vm.Arch) error
	CheckEmulation  func(vm.Arch, vm.Accel, string) error
	Firmware        func(context.Context, vm.Arch, string, string) (vm.Firmware, error)
	Socket          func(context.Context, string, string) (string, error)
}

// LocalLauncher discovers installed dependencies without prompting or modifying the host.
func LocalLauncher(esp func(context.Context) (string, error)) Launcher {
	return Launcher{
		DetachSupported: vm.DetachSupported,
		ESPEmulator:     esp,
		QEMU: func(ctx context.Context, arch vm.Arch) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, err := vm.FindQEMU(arch, runtime.GOOS); err != nil {
				return fmt.Errorf("install QEMU to run this %s simulator: %w", arch.Label(), err)
			}
			return nil
		},
		CheckEmulation: vm.CheckEmulatedGuest,
		Firmware: func(_ context.Context, arch vm.Arch, goos, brew string) (vm.Firmware, error) {
			return vm.FindFirmware(arch, goos, brew)
		},
		Socket: func(_ context.Context, goos, brew string) (string, error) {
			return vm.FindSocketVMNet(goos, brew)
		},
	}
}

// LaunchOptions requests the VM's host resources and network mode.
type LaunchOptions struct {
	NetMode                   string
	HostPort, CPUs, MemoryMiB int
}

// ForegroundHint explains how to run a VM on hosts without detached starts.
func ForegroundHint(name string, create bool) string {
	command := fmt.Sprintf("'wendy vm start %s'", name)
	if create {
		command = fmt.Sprintf("'wendy vm create %s --profile generic', then %s", name, command)
	}
	return "Run " + command + " in a separate terminal and keep it open. " +
		"Local app builds, managed robot simulators, and automatic port forwarding require macOS or Linux; on Windows, run Wendy inside WSL2."
}

// PortSearchTries bounds the scan for a free forward. Eight spans is
// enough to step past a busy development machine without hunting forever.
const PortSearchTries = 8

// Resources loads the persisted CPU and memory requirements for this guest.
func Resources(store *vm.Store, name string) (LaunchOptions, error) {
	o := LaunchOptions{CPUs: vm.DefaultCPUs, MemoryMiB: vm.DefaultMemoryMiB}
	profile, exists, err := store.ReadRobotProfile(name)
	if err != nil {
		return o, fmt.Errorf("reading robot profile for %s: %w", name, err)
	}
	if exists {
		o.CPUs, o.MemoryMiB = profile.CPUs, profile.MemoryMiB
	}
	return o, nil
}

// Resolve turns the host's capabilities and the caller's flags into a
// launchable Spec. Shared by the foreground and detached paths so the two can
// never diverge on acceleration, firmware or networking.
func (l Launcher) Resolve(ctx context.Context, name string, o LaunchOptions) (vm.Spec, *vm.Store, error) {
	if err := vm.ValidName(name); err != nil {
		return vm.Spec{}, nil, err
	}
	netMode, err := vm.ParseNetMode(o.NetMode)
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
		emulator, err := l.ESPEmulator(ctx)
		if err != nil {
			return vm.Spec{}, nil, err
		}
		spec := vm.Spec{ESPEmulatorPath: emulator, Name: name, DiskPath: store.DiskPath(name), Profile: meta.Profile, Net: vm.NetConfig{Mode: netMode, AgentPort: o.HostPort}}
		if _, err := spec.Args(); err != nil {
			return vm.Spec{}, nil, err
		}
		if err := vm.CheckHostPort(o.HostPort); err != nil {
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
	if err := l.QEMU(ctx, arch); err != nil {
		return vm.Spec{}, nil, err
	}
	accel := vm.AccelFor(arch, runtime.GOOS, runtime.GOARCH)
	if err := l.CheckEmulation(arch, accel, runtime.GOOS); err != nil {
		return vm.Spec{}, nil, err
	}

	brew := vm.BrewPrefix()
	firmware, err := l.Firmware(ctx, arch, runtime.GOOS, brew)
	if err != nil {
		return vm.Spec{}, nil, err
	}

	mac, err := store.MACAddress(name)
	if err != nil {
		return vm.Spec{}, nil, err
	}
	net := vm.NetConfig{Mode: netMode, MAC: mac}
	if net.Mode == vm.NetShared {
		socket, err := l.Socket(ctx, runtime.GOOS, brew)
		if err != nil {
			return vm.Spec{}, nil, err
		}
		net.SocketPath = socket
	} else {
		// Only user mode forwards a port. Leaving AgentPort zero in shared mode
		// keeps a loopback address that nothing listens on out of the run
		// record, and so out of `vm list`, discovery and the simulator picker.
		if err := vm.CheckHostPort(o.HostPort); err != nil {
			return vm.Spec{}, nil, err
		}
		net.AgentPort = o.HostPort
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
		MemoryMiB:            o.MemoryMiB,
		CPUs:                 o.CPUs,
		Accel:                accel,
		Net:                  net,
	}, store, nil
}

// Boot brings name to a running state and returns the address
// its agent is forwarded to, plus whether this call is what started it.
//
// Starting a VM only gets QEMU running; the guest still has to boot, so a
// caller must wait for the agent before dialling.
func (l Launcher) Boot(ctx context.Context, name string) (addr string, started bool, err error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if err := vm.ValidName(name); err != nil {
		return "", false, err
	}
	store, err := vm.NewStore()
	if err != nil {
		return "", false, err
	}
	st, err := store.Status(name)
	if err != nil {
		return "", false, err
	}
	resources, err := Resources(store, name)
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
				"find it with 'wendy discover'", ErrUnavailable, name)
		}
		return "", false, fmt.Errorf("VM %q is starting; retry in a moment", name)
	}

	if !st.Exists {
		// Ahead of the port scan below, which costs a bind and a close per
		// candidate and would otherwise run for a VM that was never created.
		return "", false, fmt.Errorf("%w: no VM named %q; create it with 'wendy vm create %s'",
			ErrUnavailable, name, name)
	}
	if !l.DetachSupported() {
		return "", false, fmt.Errorf("%w; %s", vm.ErrDetachUnsupported, ForegroundHint(name, false))
	}

	// Resolve re-checks the winner, so this only has to find a candidate.
	port, err := vm.PickHostPort(st.Meta.AgentPort, PortSearchTries)
	if err != nil {
		return "", false, err
	}
	spec, store, err := l.Resolve(ctx, name, LaunchOptions{
		NetMode:   string(vm.NetUser),
		HostPort:  port,
		MemoryMiB: resources.MemoryMiB,
		CPUs:      resources.CPUs,
	})
	if err != nil {
		return "", false, err
	}
	if err := ctx.Err(); err != nil {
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
