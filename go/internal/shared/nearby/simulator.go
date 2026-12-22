package nearby

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

// Simulators learns the hostnames of local guests through their loopback
// forward, so leaked announcements can be excluded from LAN results.
type Simulators struct {
	Statuses       func() ([]vm.Status, error)
	RecordHostname func(string, string) error
	Ask            func(context.Context, string, int) string
	Retry          time.Duration
}

const HostnameRetry = 2 * time.Second

func VMStatuses() ([]vm.Status, error) {
	store, err := vm.NewStore()
	if err != nil {
		return nil, err
	}
	return store.Statuses()
}

func RecordVMHostname(name, hostname string) error {
	store, err := vm.NewStore()
	if err != nil {
		return err
	}
	return store.RecordHostname(name, hostname)
}

// BootTimeout scales the wait with the VM's acceleration: an
// accelerated guest boots in seconds, while an emulated one runs every
// instruction in software and a cold WendyOS boot takes minutes. A running VM
// reports the acceleration it was started with; a stopped one gets what its
// recorded architecture would get on this host.
func BootTimeout(st vm.Status, err error) time.Duration {
	accel := vm.AccelFor(vm.ArchARM64, runtime.GOOS, runtime.GOARCH)
	if err == nil {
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

// isSimulatorBoard reports whether a device type names one of the Builder's
// VM boards (vm-arm64 and vm-x86-64). A positive signal: no physical
// board id starts this way, so a real device can never be filed as a VM.
func isSimulatorBoard(deviceType string) bool {
	return strings.HasPrefix(deviceType, "vm-")
}

// simulatorFilter suppresses leaked user-network announcements, not all VMs.
// At the default SLIRP address, it uses either of two signals:
//   - the device type is a VM board, whether from the devicetype TXT record
//     (classified on the sighting itself) or from an agent probe;
//   - with no board advertised, the hostname is one a local VM reported. This
//     catches a user-mode VM's leaked announcement, which advertises an
//     address (10.0.2.15) no probe can reach, on images whose agent predates
//     the TXT record.
type simulatorFilter struct {
	mu        sync.Mutex
	hostnames map[string]bool // in LANDevice.HostKey form
	changed   chan struct{}
}

// SimulatorFilter loads every hostname the VM store has on record and, for
// each running user-mode VM without one, starts asking its agent. ctx bounds
// those learners; tie it to the discovery session.
func (v Simulators) SimulatorFilter(ctx context.Context) discovery.LANFilter {
	f := &simulatorFilter{hostnames: make(map[string]bool), changed: make(chan struct{}, 1)}
	if v.Statuses == nil {
		v.Statuses = VMStatuses
	}
	if v.RecordHostname == nil {
		v.RecordHostname = RecordVMHostname
	}
	if v.Retry <= 0 {
		v.Retry = HostnameRetry
	}
	statuses, err := v.Statuses()
	if err != nil {
		return f // an unreadable store leaves the board signal, which needs no store
	}
	// Finish seeding before publishing the map to any learner goroutine.
	var learners []vm.Status
	for _, st := range statuses {
		if st.Meta.Hostname != "" {
			// Stopped VMs count too: a stale sighting or cache row of one has
			// to go the same way.
			f.hostnames[vmHostKey(st.Meta.Hostname)] = true
			continue
		}
		if !vm.IsLiteProfile(st.Meta.Profile) && st.Running && st.State.NetMode == vm.NetUser && st.State.AgentPort != 0 {
			learners = append(learners, st)
		}
	}
	for _, st := range learners {
		if v.Ask != nil {
			go f.learn(ctx, v, st)
		}
	}
	return f
}

// vmHostKey normalises a hostname the way LANDevice.HostKey does, so a
// recorded name and a sighting's compare equal regardless of case or a
// trailing .local.
func vmHostKey(hostname string) string {
	return models.LANDevice{Hostname: hostname}.HostKey()
}

func (f *simulatorFilter) Exclude(dev models.LANDevice) bool {
	if isSimulatorBoard(dev.DeviceType) {
		// A board id identifies a VM, not its owner or networking mode.
		// Preserve directly reachable shared/network VMs. The launcher uses
		// QEMU's default user-network guest address for leaked announcements.
		return dev.IPAddress == "10.0.2.15"
	}
	// A hostname is a reusable label, not a durable device identity. Never
	// hide a physical board or a normally addressed device just because a VM
	// (including a stopped one) once used its name. Legacy images without a
	// board TXT record get the fallback only at the leaked SLIRP address.
	if dev.DeviceType != "" || dev.IPAddress != "10.0.2.15" {
		return false
	}
	host := dev.HostKey()
	if host == "" {
		return false // a display name alone is no identity
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hostnames[host]
}

func (f *simulatorFilter) Changed() <-chan struct{} { return f.changed }

// learn asks a running VM's agent for its hostname over the loopback forward,
// retrying while the guest boots, then records it and signals the session to
// re-check what it has listed. Bounded by the boot budget: a VM that never
// answers is one that never announced itself either.
func (f *simulatorFilter) learn(ctx context.Context, v Simulators, st vm.Status) {
	deadline := time.Now().Add(BootTimeout(st, nil))
	for {
		if hostname := v.Ask(ctx, st.Name, st.State.AgentPort); hostname != "" {
			// Best-effort: a store that cannot be written costs the next
			// session one re-learn, nothing more.
			_ = v.RecordHostname(st.Name, hostname)
			f.mu.Lock()
			f.hostnames[vmHostKey(hostname)] = true
			f.mu.Unlock()
			// Non-blocking: one pending signal covers any number of learners,
			// since the session re-checks everything on each.
			select {
			case f.changed <- struct{}{}:
			default:
			}
			return
		}
		if time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(v.Retry):
		}
	}
}
