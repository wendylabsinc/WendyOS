package commands

import (
	"context"
	"fmt"
	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/shared/pintarget"
	"slices"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/nearby"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

// vmDeviceIDPrefix marks a discovery row as a local VM rather than a device on
// the network. Dotless, so resolveTargetInner still treats it as a provider-ish
// key rather than an address.
const vmDeviceIDPrefix = "vm:"

// vmProbeBudget bounds the whole sweep, matching usbDirectProbeBudget's role
// for the USB probe.
const vmProbeBudget = 8 * time.Second

// vmStatusesFn reports what the local VM store holds. A seam so tests can
// describe a set of VMs directly, rather than having to hold a real run lock
// to make one look running.
var vmStatusesFn = pintarget.Statuses

// vmRecordHostnameFn remembers the hostname a VM's guest reported. A seam so
// tests never write to the developer's real VM store.
var vmRecordHostnameFn = nearby.RecordVMHostname

// vmHostAddr maps a guest agent port onto the host side of a VM's forward.
// The forward maps host port onto the guest's plaintext port and port+1 onto
// its mTLS port, so a guest port shifts by the same delta to reach the host.
func vmHostAddr(hostPort, guestPort int) string {
	return fmt.Sprintf("127.0.0.1:%d", hostPort+guestPort-defaultAgentPort)
}

// probeLocalVMDevices returns a row for every running user-mode VM whose agent
// answers on its forwarded loopback port, and records each guest's hostname so
// its stray mDNS announcement is recognised from then on.
//
// Shared-mode VMs are skipped: they are on a real segment where mDNS finds
// them. Those reachable sightings stay on Local; only leaked user-network
// sightings are filtered. User-mode VMs are reachable only through
// the forward, so this probe is the only way to list them with an address.
func probeLocalVMDevices(ctx context.Context) []models.LANDevice {
	statuses, err := vmStatusesFn()
	if err != nil {
		return nil
	}

	type candidate struct {
		name string
		port int
	}
	var candidates []candidate
	for _, st := range statuses {
		if !vm.IsLiteProfile(st.Meta.Profile) && st.Running && st.State.NetMode == vm.NetUser && st.State.AgentPort != 0 {
			candidates = append(candidates, candidate{st.Name, st.State.AgentPort})
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	// Bounded like the USB probe: a QEMU forward accepts on the host before it
	// checks the guest, so a booting VM passes the connect gate and reaches the
	// full auto-TLS ladder. Without a budget discovery would block on it.
	pctx, cancel := context.WithTimeout(ctx, vmProbeBudget)
	defer cancel()

	results := make([]*models.LANDevice, len(candidates))
	var wg sync.WaitGroup
	for i, c := range candidates {
		wg.Add(1)
		go func(i int, c candidate) {
			defer wg.Done()
			hostAddrFor := func(guestPort int) string { return vmHostAddr(c.port, guestPort) }
			if !anyAgentPortAnswers(pctx, hostAddrFor) {
				return
			}
			conn, resp, err := probeSimulatorAgent(pctx, c.name, hostAddrFor(defaultAgentPort))
			if err != nil || resp == nil {
				return
			}
			defer conn.Close()
			isMTLS := conn.IsMTLS
			// Best-effort: a store that cannot be written costs the next session
			// one re-learn, nothing more.
			_ = vmRecordHostnameFn(c.name, resp.GetHostname())
			advertisedPort := c.port
			if isMTLS {
				advertisedPort += agentMTLSPortOffset
			}
			results[i] = &models.LANDevice{
				ID:          vmDeviceIDPrefix + c.name,
				DisplayName: c.name,
				// Hostname stays empty on purpose. Every VM booted from the
				// same image reports the same guest hostname, and the dedup key
				// prefers the hostname -- two VMs would collapse into one row.
				IPAddress: "127.0.0.1",
				// A provisioned agent advertises its mTLS port; lanAgentAddresses
				// subtracts the offset back off to recover what to dial.
				Port:            advertisedPort,
				IsMTLS:          isMTLS,
				InterfaceType:   string(models.InterfaceLAN),
				IsWendyDevice:   true,
				AgentVersion:    resp.GetVersion(),
				OS:              resp.GetOs(),
				OSVersion:       resp.GetOsVersion(),
				CPUArchitecture: resp.GetCpuArchitecture(),
				DeviceType:      resp.GetDeviceType(),
			}
		}(i, c)
	}
	wg.Wait()

	var out []models.LANDevice
	for _, r := range results {
		if r != nil {
			out = append(out, *r)
		}
	}
	return out
}

// discoverLocalTargets runs ordinary discovery plus the sources that only this
// machine can see: USB-direct links and local VMs.
// The launcher forwards a span of host ports starting at its own default, and
// that span has to cover the port provisioning moves the agent to -- otherwise
// a provisioned VM silently goes unreachable. The constants live in two
// packages, so this is what keeps them honest: a mismatch fails to compile.
var (
	_ = [1]struct{}{}[defaultAgentPort-vm.DefaultAgentPort]
	_ = [1]struct{}{}[vm.AgentPortSpan-(agentMTLSPortOffset+1)]
)

func discoverLocalTargets(ctx context.Context, opts discovery.DiscoveryOptions) (*models.DevicesCollection, error) {
	var vms []models.LANDevice
	var mesh sessionbroker.OperatorDirectory
	var liteUSB []models.ExternalDevice
	var wg sync.WaitGroup
	if slices.Contains(opts.Types, models.InterfaceUSB) && !shouldIncludeExternal(opts) {
		wg.Add(1)
		go func() { defer wg.Done(); liteUSB = providers.DiscoverLiteUSB(ctx, discovery.NewSerialDiscovery()) }()
	}
	if includeMeshDiscovery(opts) {
		wg.Add(1)
		go func() { defer wg.Done(); mesh = readMeshDiscovery(ctx) }()
	}
	// Same filter as the USB-direct probe: both synthesise LAN-type rows, so
	// both run exactly when LAN discovery would.
	if shouldProbeUSBDirect(opts) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			vms = probeLocalVMDevices(ctx)
		}()
	}
	collection, err := discoverWithUSBDirect(ctx, opts)
	wg.Wait()
	if collection == nil {
		collection = &models.DevicesCollection{}
	}
	collection.ExternalDevices = append(collection.ExternalDevices, liteUSB...)
	// Merged in even when LAN discovery failed, so the rows are there for a
	// caller that renders a partial result. Both of today's callers surface
	// the error instead, which is why the error is still returned.
	attachSimulators(collection, vms)
	if includeMeshDiscovery(opts) {
		// A deliberately long physical scan must not publish an old mesh view
		// as current. Refresh just this cheap observation when it aged out.
		if mesh.State == "ready" && time.Now().UnixMilli()-mesh.Captured > 10000 && ctx.Err() == nil {
			mesh = readMeshDiscovery(ctx)
		}
		collection.MeshDevices, collection.MeshDiscovery = meshCollection(mesh)
	}
	return collection, err
}

// attachSimulators lists the VM rows apart from the LAN devices. A VM is
// reached like a LAN device but is not one, and a JSON reader asking for
// devices on the network must not have to filter it out.
func attachSimulators(collection *models.DevicesCollection, vms []models.LANDevice) {
	collection.Simulators = append(collection.Simulators, vms...)
}

// simulatorHostnameRetry is how often the filter re-asks a running VM that has
// not answered yet, and simulatorHostnameAskBudget bounds one ask: QEMU's
// forward accepts before the guest listens, so a booting VM passes the connect
// gate and then hangs the TLS ladder without a bound.
var (
	simulatorHostnameRetry     = nearby.HostnameRetry
	simulatorHostnameAskBudget = 3 * time.Second
)

func newSimulatorFilter(ctx context.Context) discovery.LANFilter {
	return (nearby.Simulators{Statuses: vmStatusesFn, RecordHostname: vmRecordHostnameFn, Ask: askVMHostname, Retry: simulatorHostnameRetry}).SimulatorFilter(ctx)
}

// askVMHostname makes one bounded attempt to read the guest's hostname
// through the forward at port; "" when the agent is not answering yet.
func askVMHostname(ctx context.Context, name string, port int) string {
	actx, cancel := context.WithTimeout(ctx, simulatorHostnameAskBudget)
	defer cancel()
	hostAddrFor := func(guestPort int) string { return vmHostAddr(port, guestPort) }
	if !anyAgentPortAnswers(actx, hostAddrFor) {
		return ""
	}
	conn, resp, err := probeSimulatorAgent(actx, name, hostAddrFor(defaultAgentPort))
	if err != nil || resp == nil {
		return ""
	}
	defer conn.Close()
	return resp.GetHostname()
}
