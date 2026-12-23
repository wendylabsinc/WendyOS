package commands

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentplatform"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentupgrade"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	ble "github.com/wendylabsinc/wendy/go/internal/shared/ble/management"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/nearby"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	"github.com/wendylabsinc/wendy/go/internal/shared/terminaloutput"
	"github.com/wendylabsinc/wendy/go/internal/shared/timeproof"
	"github.com/wendylabsinc/wendy/go/internal/shared/version"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"golang.org/x/term"
)

// confirmFn asks a yes/no question defaulting to Yes (empty input / Enter
// counts as yes), using the shared styled tui.Confirm prompt. It is a package
// var so tests can stub it. The question must not carry a "[Y/n]" suffix — the
// prompt renders its own hint. A cancelled prompt (Ctrl+C / q) counts as no.
var confirmFn = func(question string) bool {
	ok, err := tui.ConfirmDefaultYes(question, tea.WithOutput(stderrPromptWriter()))
	return err == nil && ok
}

// stderrPromptWriter is stderr unless a command chose another terminal for
// its prompts.
func stderrPromptWriter() io.Writer {
	if w, ok := tui.PromptOutput(); ok {
		return w
	}
	return os.Stderr
}

// confirmDefaultNoFn asks a yes/no question defaulting to No (empty input /
// Enter counts as no). Used for actions such as applying an OS update. Stubbed
// in tests.
var confirmDefaultNoFn = func(question string) bool {
	ok, err := tui.Confirm(question, tea.WithOutput(stderrPromptWriter()))
	return err == nil && ok
}

// refreshCurrentCertsFn renews the current auth context only (WDY-3864);
// stubbed in tests.
var refreshCurrentCertsFn = func(ctx context.Context) error { return refreshCerts(ctx, false) }

// refreshCertsForAuthFn renews one auth entry; stubbed in tests.
var refreshCertsForAuthFn = refreshCertsForAuth

// maxHandshakeTimeoutRetries bounds automatic retries of a direct device
// connection that failed with a handshake-timeout-class error (see
// isReachabilityTimeoutError) rather than a genuine rejection. Post-quantum
// ML-DSA mTLS handshakes are slow enough on constrained hardware (Jetson,
// Raspberry Pi) that even the widened mtlsProbeTimeout occasionally isn't
// enough under load; retrying turns that one-in-a-few flake into a reliable
// connect instead of surfacing a misleading "Unauthorized" error for a device
// that is up and holds a perfectly valid certificate.
const maxHandshakeTimeoutRetries = 2

// retryOnHandshakeTimeout automatically retries a direct device connection up
// to maxHandshakeTimeoutRetries times when cause is a transient mTLS
// handshake timeout rather than a genuine certificate rejection. Unlike
// certificate refresh, this runs unconditionally (no interactive prompt or
// jsonOutput gate) because
// retrying a bare timeout has no side effects and no plausible downside — it
// only ever repeats the same connect attempt.
//
// Returns (conn, nil, true) once a retry connects. On failure it returns
// (nil, cause, false) where cause is the *freshest* error observed: if a retry
// stops looking like a timeout (e.g. the device now rejects the cert outright),
// that newer, more specific error is surfaced instead of the original timeout,
// so the caller's downstream handling — including the interactive cert-refresh
// offer — diagnoses the real failure rather than the flake. A persistently
// timing-out or genuinely-unreachable device still fails in bounded time.
func retryOnHandshakeTimeout(ctx context.Context, cause error, retry func() (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error, bool) {
	if !agentdial.IsReachabilityTimeoutError(cause) || agentdial.IsTLSCertificateError(cause) {
		return nil, cause, false
	}
	for attempt := 1; attempt <= maxHandshakeTimeoutRetries; attempt++ {
		if ctx.Err() != nil {
			return nil, cause, false
		}
		if !jsonOutput {
			// The trigger is any timeout-class error (isReachabilityTimeoutError
			// also matches a bare dial timeout to a down device), not strictly a
			// handshake stall, so keep the wording generic.
			fmt.Fprintf(terminaloutput.Stderr, "connection timed out; retrying (%d/%d)...\n", attempt, maxHandshakeTimeoutRetries)
		}
		conn, err := retry()
		if err == nil {
			return conn, nil, true
		}
		cause = err
		if !agentdial.IsReachabilityTimeoutError(err) || agentdial.IsTLSCertificateError(err) {
			return nil, cause, false
		}
	}
	return nil, cause, false
}

type agentProbePinKey struct{}

// getAgentVersionAtAddress also returns the device identity the TLS handshake
// verified, or the zero identity when it proved none.
var getAgentVersionAtAddress = func(ctx context.Context, address string) (bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error) {
	pinKey, _ := ctx.Value(agentProbePinKey{}).(string)
	if pinKey == "" {
		pinKey = cliDial.PinKeyForAddr(address)
	}
	if isUnboundSetupSelection(ctx) {
		if target, handled, err := connectUnboundSetupTarget(ctx, pinKey, address); handled {
			if err != nil {
				return false, nil, certs.WendyIdentity{}, err
			}
			defer target.Close()
			version, _ := target.Agent.CachedAgentVersion()
			return false, version, certs.WendyIdentity{}, nil
		}
	}
	conn, mtlsErr, err := cliDial.ConnectKeyed(ctx, address, pinKey)
	if err != nil {
		return false, nil, certs.WendyIdentity{}, errors.Join(err, mtlsErr)
	}
	defer conn.Close()

	// A local-key connection to a Closed device is TLS but not the cloud
	// mTLS this flag stands for (a Provisioned row, its mTLS port advertised):
	// a Closed device advertises its plaintext port.
	cloudMTLS := conn.IsMTLS && !conn.IsLocalOperator
	resp, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
	if err != nil {
		return cloudMTLS, resp, certs.WendyIdentity{}, errors.Join(mtlsErr, err)
	}
	// Normalised as discovery normalises an advertised principal, so the two
	// compare as equal strings.
	var proved certs.WendyIdentity
	if observed, ok := conn.ObservedServerIdentity(); ok {
		if device, err := meshid.DeviceFromPrincipal(observed.Principal); err == nil {
			proved = certs.WendyIdentity{Principal: device.Principal(), TenantUUID: device.Tenant().String()}
		}
	}
	return cloudMTLS, resp, proved, nil
}

var discoverLANDevices = func(ctx context.Context, timeout time.Duration) ([]models.LANDevice, error) {
	return discovery.CollectLAN(ctx, cliLANStreamOptions(ctx), timeout)
}

var isInteractiveTerminalFn = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

// humanPresentFn reports whether a person is at a terminal driving this
// command: stdin is a terminal, so someone can see what happens and respond.
// It gates what only makes sense with a person there — launching a GUI app
// (Docker Desktop), opening a browser, waiting on a daemon they may be
// starting. Unlike isInteractiveTerminal it does not need stdout to be a
// terminal, so `wendy run | tee build.log` typed in a terminal still counts,
// while agent shells and CI (no terminal on stdin) take the non-interactive
// path. Prompts keep checking isInteractiveTerminal: they draw on stdout.
var humanPresentFn = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// humanPresent reports whether a person can respond; see humanPresentFn.
func humanPresent() bool {
	return humanPresentFn()
}

var runAgentConnectionSpinner = func(ctx context.Context, label string, fn func(context.Context) (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	spin := tui.NewSpinner(label)
	if progressHintsOff(ctx) {
		spin = spin.WithoutHints()
	}
	prog := tui.NewProgressProgram(spin)

	var (
		conn   *grpcclient.AgentConnection
		runErr error
		doneCh = make(chan struct{})
	)
	go func() {
		defer close(doneCh)
		conn, runErr = fn(ctx)
		// Keep spinner teardown quiet; callers handle the returned error.
		prog.Send(tui.SpinnerDoneMsg{})
	}()

	finalModel, err := tui.RunProgram(prog)
	if err != nil {
		cancel()
		<-doneCh
		if conn != nil {
			conn.Close()
		}
		return nil, fmt.Errorf("spinner TUI: %w", err)
	}

	if sm, ok := finalModel.(tui.SpinnerModel); ok && !sm.Done() {
		cancel()
		<-doneCh
		if conn != nil {
			conn.Close()
		}
		return nil, ErrUserCancelled
	}

	<-doneCh
	return conn, runErr
}

// ErrUserCancelled is returned when the user cancels an interactive prompt (e.g. Ctrl+C).
var ErrUserCancelled = errors.New("cancelled")

// lanAgentAddresses returns candidate gRPC addresses for a LAN device.
// Prefer the discovered IP address so commands still work when .local
// hostname resolution is unavailable on the host machine.
//
// For provisioned (mTLS) devices the Avahi advertisement carries the mTLS
// port. connectWithAutoTLS derives the mTLS port as plaintext plus
// agentMTLSPortOffset, so we subtract that offset here to keep that
// convention working correctly.
// lanAgentPort derives the plaintext gRPC port to dial for a LAN device,
// undoing the mTLS-port offset baked into a provisioned device's advertisement
// (connectWithAutoTLS adds it back). Shared by lanAgentAddresses and
// lanDialCandidates so both agree on the port for every address.
func lanAgentPort(dev models.LANDevice) int {
	port := dev.Port
	if port == 0 {
		port = agentdial.DefaultPort
	}
	if dev.IsMTLS && dev.Port != 0 && port > agentdial.MTLSPortOffset {
		port -= agentdial.MTLSPortOffset // advertised port is mTLS; connectWithAutoTLS will add the offset back
	}
	return port
}

func lanAgentAddresses(dev models.LANDevice) []string {
	if dev.Mesh {
		return []string{dev.Hostname}
	}
	port := lanAgentPort(dev)

	ip, hostname := strings.TrimSpace(dev.IPAddress), strings.TrimSpace(dev.Hostname)
	hosts := []string{ip, hostname}
	// A zoned IPv6 literal (fe80::5741:1%enx0) can only come from the USB
	// well-known-address probe, which just proved the agent answers there. Such
	// a device is typically one whose mDNS is broken — that is why the probe
	// found it — so its .local name costs a full resolver timeout plus a dial
	// timeout before the address that works is even tried. It stays first.
	if strings.TrimSpace(dev.USB) != "" && !strings.Contains(ip, "%") {
		// A USB-NCM path exists. The routed Wi-Fi IP (dev.IPAddress) may be
		// black-holed by AP isolation on residential routers, so try the
		// link-local .local hostname (reachable over USB) first.
		hosts = []string{hostname, ip}
	}

	var addresses []string
	seen := make(map[string]bool)
	for _, host := range hosts {
		if host == "" || seen[host] {
			continue
		}
		seen[host] = true
		addresses = append(addresses, agentdial.HostPort(host, port))
	}

	return addresses
}

func preferredLANAddress(dev models.LANDevice) string {
	addresses := lanAgentAddresses(dev)
	if len(addresses) == 0 {
		return ""
	}
	return addresses[0]
}

// lanDialCandidates returns every gRPC address the dial ladder should try for a
// picked LAN device, capped at maxDialCandidates. It starts from
// lanAgentAddresses (primary IP + hostname, with the USB-first ordering that
// path already applies) and appends every OTHER interface address the device was
// seen at (dev.Addresses — e.g. a USB link-local when WiFi was the primary, or
// vice versa). Without this the picker collapsed a multi-homed device to a single
// address and the ladder never saw the reachable sibling; see the discovery
// Addresses union in internal/shared/discovery/stream.go.
func lanDialCandidates(ctx context.Context, dev models.LANDevice) []string {
	dev = cliDial.PreferCableCandidate(ctx, dev)
	base := lanAgentAddresses(dev)
	if len(dev.Addresses) == 0 {
		return base
	}
	port := lanAgentPort(dev)
	seen := make(map[string]bool, len(base))
	out := make([]string, 0, len(base)+len(dev.Addresses))
	for _, a := range base {
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	for _, ip := range cliDial.OrderRoutedDialCandidates(dev.Addresses, dev.WiredAddresses) {
		hp := agentdial.HostPort(ip, port)
		if seen[hp] {
			continue
		}
		seen[hp] = true
		out = append(out, hp)
	}
	if len(out) > agentdial.MaxDialCandidates {
		out = out[:agentdial.MaxDialCandidates]
	}
	return out
}

// resolveLANAgentVersion tries the discovered LAN addresses in order and
// returns the first one that answers GetAgentVersion, along with whether that
// connection used mTLS and the device identity its handshake verified.
func resolveLANAgentVersion(ctx context.Context, dev models.LANDevice) (string, bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error) {
	if dev.Mesh {
		// Never send mesh ULAs through the host network or probe another identity.
		picked, err := connectMeshSelector(ctx, dev.Hostname)
		if err != nil {
			return "", false, nil, certs.WendyIdentity{}, err
		}
		defer picked.Close()
		version, ok := picked.Agent.CachedAgentVersion()
		if !ok {
			version, err = picked.Agent.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
			if err != nil {
				return "", false, nil, certs.WendyIdentity{}, err
			}
			picked.Agent.CacheAgentVersion(version)
		}
		return dev.Hostname, true, version, certs.WendyIdentity{}, nil
	}

	// connectWithAutoTLSDiagnostics tries every stored org cert in turn, so the
	// per-address budget must cover all of them — otherwise a device whose org
	// isn't the user's first cert is cancelled before its cert is reached, even
	// though `wendy device info` (uncapped context) connects to it fine.
	budget := agentdial.LanAddressProbeBudget(len(agentdial.LoadAllCerts()))
	var probeErrors []error
	for _, address := range lanAgentAddresses(dev) {
		attemptCtx, cancel := context.WithTimeout(ctx, budget)
		attemptCtx = context.WithValue(attemptCtx, agentProbePinKey{}, pinKeyForLANDevice(&dev))
		isMTLS, resp, proved, err := getAgentVersionAtAddress(attemptCtx, address)
		cancel()
		if err == nil {
			return address, isMTLS, resp, proved, nil
		}
		// Another address cannot fix a missing selected-name binding or a
		// proved identity mismatch. Preserve that refusal before recovery.
		if errors.Is(err, certs.ErrExpectedDeviceIdentity) || isLANIdentityFailure(err) {
			return "", false, nil, certs.WendyIdentity{}, err
		}
		probeErrors = append(probeErrors, err)
		if ctx.Err() != nil {
			break
		}
	}
	if len(probeErrors) == 0 {
		probeErrors = append(probeErrors, fmt.Errorf("no LAN address available for %q", dev.DisplayName))
	}
	return "", false, nil, certs.WendyIdentity{}, errors.Join(probeErrors...)
}

// resolveLANVersion queries a single LAN device's gRPC endpoint to populate
// version metadata. It also returns whether that connection used mTLS.
func resolveLANVersion(ctx context.Context, dev models.LANDevice) (models.LANDevice, bool, error) {
	_, isMTLS, resp, proved, err := resolveLANAgentVersion(ctx, dev)
	if err != nil {
		return dev, false, err
	}
	dev = stampProvedIdentity(dev, proved)
	// The probe may have been answered in plaintext by any host on the network,
	// and these three strings are rendered as they are.
	dev.AgentVersion = discovery.SanitiseDisplayName(resp.GetVersion())
	dev.DeviceType = resp.GetDeviceType()
	dev.OS = discovery.SanitiseDisplayName(resp.GetOs())
	dev.OSVersion = discovery.SanitiseDisplayName(resp.GetOsVersion())
	dev.CPUArchitecture = resp.GetCpuArchitecture()
	return dev, isMTLS, nil
}

// stampProvedIdentity sets a LAN row's identity to what TLS proved (none when it
// proved nothing); a mesh row's identity belongs to the router observation.
func stampProvedIdentity(dev models.LANDevice, proved certs.WendyIdentity) models.LANDevice {
	if !dev.Mesh {
		dev.PrincipalURI, dev.TenantUUID = proved.Principal, proved.TenantUUID
	}
	return dev
}

// lanProber is the CLI's discovery.LANProber: it probes a device's agent for
// version metadata and stamps the connection's authoritative mTLS status onto
// the returned device.
func lanProber(ctx context.Context, dev models.LANDevice) (models.LANDevice, error) {
	resolved, isMTLS, err := resolveLANVersion(ctx, dev)
	if err != nil {
		dev.ProbeFailure = lanProbeFailure(dev, err, agentdial.LoadAllCerts())
		return dev, err
	}
	resolved.ProbeFailure = nil
	resolved.IsMTLS = isMTLS
	return resolved, nil
}

// lanStreamFn is a seam over discovery.StreamLAN so tests can substitute a
// fake event stream; production never reassigns it.
var lanStreamFn = discovery.StreamLAN

// lanRowState maps one streaming LAN discovery event onto the row state a
// surface renders it as, plus whether the row is marked insecure. Shared by
// the device picker and the discover TUI so the two can never drift.
//
//   - a live sighting no probe has answered for yet is "verifying" (spinner);
//   - a probe that failed on a device mDNS can see stops the spinner: the row
//     shows the failure glyph and may show the probe-failure hint;
//   - only a successful probe can speak for the connection's mTLS status,
//     so nothing else ever marks a row insecure.
//
// Consumers omit cached and offline events before mapping visible rows.
func lanRowState(ev discovery.LANEvent) (probe tui.ProbeState, insecure bool) {
	switch {
	case ev.ProbeFailed:
		return tui.ProbeFailed, false
	case ev.Probed:
		return tui.ProbeOK, !ev.Device.IsMTLS
	default:
		return tui.ProbePending, false
	}
}

// cliLANStreamOptions is the CLI's single definition of how a LAN scan should
// run: read/write the on-disk cache to probe known addresses immediately,
// show devices after an agent probe succeeds or mDNS resolves their service,
// and keep this machine's own VMs out of the list (see
// simulatorFilter). Every CLI surface that collects LAN devices — the discover
// TUI, the run picker, one-shot/JSON discover, MCP's device_list, fleet
// commands, and the batch helpers below — shares this so they all get the
// same cache+probe acceleration and the same idea of what a device is. ctx
// bounds the filter's background learning; pass the session's.
func cliLANStreamOptions(ctx context.Context) discovery.StreamOptions {
	return nearby.LANOptions(lanProber, newSimulatorFilter(ctx))
}

// SelectedDevice represents either a gRPC agent, BLE device, or an external provider device.
type SelectedDevice struct {
	// Exactly one of Agent/Bluetooth/External is set.
	Agent     *grpcclient.AgentConnection
	Bluetooth *models.BluetoothDevice
	External  *models.ExternalDevice
	Provider  providers.DeviceProvider
	// PinKey is the name the device pin for this selection is filed under: the
	// hostname behind the picker row the user chose. It is the only part of a
	// picker selection that identifies a device durably — the address came from
	// discovery, and a pin keyed on a DHCP lease would be worthless. Empty for
	// selections with no hostname to key on, which are left unenforced (see
	// enforceSelectedDevicePin).
	PinKey string
	// Selector preserves a cloud target after its tunnel is connected.
	Selector string
	// Explicit enrollment defers saving its verified replacement until old-pin cleanup.
	recordEnrollmentBinding func(func() error)
	// unverifiedSetup marks a plaintext connection to an unbound device that
	// only self-reported NotProvisioned; nothing authenticated the peer.
	unverifiedSetup bool
	// unverifiedSetupAccepted records the user's consent to send Wi-Fi
	// credentials over such a connection.
	unverifiedSetupAccepted bool
}

// Close releases any resources held by this SelectedDevice.
func (s *SelectedDevice) Close() {
	if s.Agent != nil {
		s.Agent.Close()
	}
}

// isLiteTarget reports whether target is a Wendy Lite device.
func isLiteTarget(target *SelectedDevice) bool {
	return target.External != nil && target.External.ProviderKey == "wendy-lite"
}

// resolveDeviceAddress turns --device into the address to dial and the key its
// pin is filed under.
//
// pinKey is derived from addr by pinKeyForAddr — the very function the dial
// ladder uses on the address it is handed — so the key a connection is CHECKED
// against and the key it is DIALLED with are the same function of the same
// input, and cannot drift apart. That matters more than it looks: a host pinned
// under one key and verified under another would leave enforcement switched off
// while every log line and config entry said it was on.
func resolveDeviceAddress() (addr string, pinKey string, err error) {
	hostname := deviceFlag
	if hostname == "" {
		return "", "", commandErrorf(errNoDevice, "%s", noDeviceMessage)
	}
	if err := rejectNumericDeviceName(hostname); err != nil {
		return "", "", err
	}
	// If the hostname already contains a port, use it as-is.
	addr = hostname
	if _, _, splitErr := net.SplitHostPort(hostname); splitErr != nil {
		addr = agentdial.HostPort(hostname, agentdial.DefaultPort)
	}
	// A running VM's mTLS forward is dialled, and keyed, as the VM.
	addr = cliDial.VMForwardDialAddr(addr)
	return addr, cliDial.PinKeyForAddr(addr), nil
}

// isInteractiveTerminal returns true when both stdin and stdout are TTYs,
// meaning it is safe to show interactive Bubble Tea prompts.
func isInteractiveTerminal() bool {
	return isInteractiveTerminalFn()
}

// deferProvisionedMTLSCheck starts the "does this address advertise an
// mTLS-only agent?" mDNS browse concurrently with the connection attempt and
// returns a getter for its result. The browse (~0.5s) is only consulted when a
// plaintext probe FAILS — to tell an unprovisioned device apart from a
// provisioned one rejecting plaintext — so on the common success path the
// getter is never called and the browse stays off the critical path. Starting
// it now (rather than after the probe) keeps the observation tied to this
// connection attempt, matching the original eager-snapshot intent.
func deferProvisionedMTLSCheck(ctx context.Context, addr string) func() bool {
	// Snapshot the discovery hook here, on the caller's goroutine. The browse
	// below outlives this function, and tests swap this seam back in t.Cleanup —
	// reading it from inside the goroutine races that restore.
	discover := discoverLANDevices
	ch := make(chan bool, 1)
	go func() { ch <- provisionedAgentAdvertisedMTLSVia(ctx, discover, addr) }()
	var (
		once sync.Once
		res  bool
	)
	return func() bool {
		once.Do(func() { res = <-ch })
		return res
	}
}

func connectAgentAtAddress(ctx context.Context, addr string) (*grpcclient.AgentConnection, error) {
	return connectAgentAtAddressWithProvisionedHint(ctx, addr, func() bool { return false })
}

// extraCandidates, when non-empty, are additional pre-resolved host:port
// addresses the dial ladder should try alongside addr — used by the picker to
// feed every interface a multi-homed device was seen at, so a device reachable
// only over its USB link is still dialed even when addr (its WiFi IP) is not.
func connectAgentAtAddressWithProvisionedHint(ctx context.Context, addr string, provisionedMTLS func() bool, extraCandidates ...string) (*grpcclient.AgentConnection, error) {
	return connectAgentAtAddressKeyed(ctx, addr, "", provisionedMTLS, extraCandidates...)
}

// connectAgentAtAddressKeyed is connectAgentAtAddressWithProvisionedHint
// dialling under pinKey, a key the caller already derived for addr (see
// connectWithAutoTLSDiagnosticsKeyed); "" derives it here, as always.
func connectAgentAtAddressKeyed(ctx context.Context, addr, pinKey string, provisionedMTLS func() bool, extraCandidates ...string) (*grpcclient.AgentConnection, error) {
	tm := phaseTimer()
	conn, mtlsErr, err := cliDial.ConnectKeyed(ctx, addr, pinKey, extraCandidates...)
	if err != nil {
		return nil, err
	}
	tm("  ↳ mTLS attempts (connectWithAutoTLSDiagnostics)")
	if !conn.IsMTLS {
		// gRPC plaintext connections are lazy. Probe before returning so
		// command UIs don't surface delayed transport errors, and so provisioned
		// agents that only expose the mTLS port can report an auth error.
		probeCtx, cancel := context.WithTimeout(ctx, agentdial.AgentPlaintextProbeTimeout)
		resp, probeErr := conn.AgentService.GetAgentVersion(probeCtx, &agentpb.GetAgentVersionRequest{})
		cancel()
		tm("  ↳ plaintext probe (GetAgentVersion)")
		if probeErr != nil {
			conn.Close()
			// The provisionedMTLS observation was initiated at connection time
			// (concurrently with this attempt); consult it now to tell an
			// unprovisioned device apart from a provisioned one rejecting
			// plaintext, rather than launching a second, later browse.
			if provisionedMTLS() {
				return nil, agentdial.ProvisionedAgentConnectError(mtlsErr)
			}
			return nil, probeErr
		}
		conn.CacheAgentVersion(resp)
	}
	// This is the choke point's only real proof-of-life exit: conn.IsMTLS
	// means dialAgentLadder already verified it with a live probe, and the
	// plaintext branch just passed its own probe above. connectWithAutoTLSDiagnostics
	// itself can't make this call — a lazy plaintext grpc.NewClient "succeeds"
	// whether or not anything is listening — so the device-cache warm-up write
	// lives here instead, where a down device (e.g. mid-restart polling loops
	// like waitForAgentRestart, which calls the lower-level connectWithAutoTLS
	// and never reaches this function) can't phantom-refresh its cache entry.
	cliDial.CacheConnectSuccess(addr, conn)
	return conn, nil
}

func connectResolvedAgent(ctx context.Context, hostname, addr string) (*grpcclient.AgentConnection, error) {
	return connectResolvedAgentWithProvisionedHint(ctx, hostname, addr, func() bool { return false })
}

func connectResolvedAgentWithProvisionedHint(ctx context.Context, hostname, addr string, provisionedMTLS func() bool) (*grpcclient.AgentConnection, error) {
	return connectResolvedAgentKeyed(ctx, hostname, addr, "", provisionedMTLS)
}

// connectResolvedAgentKeyed is connectResolvedAgentWithProvisionedHint
// dialling under pinKey, the key a front door derived once for addr and judges
// the connection under afterwards; "" derives it inside the ladder, as always
// (see connectWithAutoTLSDiagnosticsKeyed). hostname is only the name shown.
func connectResolvedAgentKeyed(ctx context.Context, hostname, addr, pinKey string, provisionedMTLS func() bool) (*grpcclient.AgentConnection, error) {
	conn, err := connectAgentAtAddressKeyed(ctx, addr, pinKey, provisionedMTLS)
	if err != nil {
		return nil, newDeviceDialError(addr, err)
	}
	return conn, nil
}

// connectToAgent establishes a gRPC connection to the target device.
// If the CLI has auth certs, it connects via mTLS on the secure port.
// Otherwise, it falls back to plaintext on the default port.
// If no device is specified via --device or WENDY_DEVICE, an interactive device
// picker is presented (unless running in --json mode).
func connectToAgent(ctx context.Context, opts ...resolveOption) (*grpcclient.AgentConnection, error) {
	conn, err := connectToAgentInner(ctx, opts...)
	// A changed identity the user accepts is saved, then connected to again;
	// a second change (its certificate key) may follow the first.
	for range 2 {
		retry, confirmErr := acceptChangedIdentity(err, resolveOptionsNoIdentityPrompt(opts))
		if !retry {
			err = confirmErr
			break
		}
		conn, err = connectToAgentInner(ctx, opts...)
	}
	if err != nil {
		if cloudConn, cloudErr, attempted := connectUnresolvedCloudName(ctx, deviceFlag, err, opts...); attempted {
			conn, err = cloudConn, cloudErr
		}
	}
	if err == nil {
		noteEnvDevice("")
	}
	return conn, err
}

// connectToAgentInner is connectToAgent minus the WENDY_DEVICE notice, which
// waits until a connection exists so a failed connect never claims a target.
func connectToAgentInner(ctx context.Context, opts ...resolveOption) (*grpcclient.AgentConnection, error) {
	cfg := resolveConfig{excludeProviderKeys: make(map[string]bool)}
	for _, o := range opts {
		o(&cfg)
	}
	ctx = robotRuntimePromptContext(ctx, cfg.nonInteractive)
	// connectToAgent only ever returns a gRPC connection, so a BLE device is
	// never a usable answer here — never scan for or offer one, whatever the
	// caller passed. BLE-capable commands use resolveTarget + IncludeBluetooth.
	cfg.includeBluetooth = false

	// Admin-entitled on-device container: dial the local socket, skip discovery.
	if conn, ok, err := dialAgentSocketIfSet(ctx); ok {
		return conn, err
	}

	if cloudCfg, ok := cloudDeviceConfigFromContext(ctx); ok {
		conn, err := connectToCloudAgent(ctx, cloudCfg.CloudGRPC, cloudCfg.DeviceName, cloudCfg.BrokerURL)
		if err != nil {
			return nil, err
		}
		if !cfg.suppressProvisioningHint {
			suggestProvisioning(conn)
		}
		return conn, nil
	}

	device := deviceFlag
	// Before resolveDeviceAddress, whose error would otherwise fall through to
	// the interactive picker below.
	if err := rejectNumericDeviceName(device); err != nil {
		return nil, err
	}
	if cfg.readOnlyMonitoring {
		if conn, matched, err := connectRunningSimulator(ctx, device); matched {
			return conn, err
		}
	}
	if picked, matched, err := connectNamedDeviceSelector(ctx, device, cfg.suppressUpdateCheck); matched {
		if err != nil {
			return nil, err
		}
		return selectedAgent(picked)
	}
	addr, pinKey, err := resolveDeviceAddress()
	if err == nil {
		// The name the user asked for, used both to talk about this device and
		// to decide which device is acceptable — see resolveDeviceAddress.
		hostname := pinKey
		// Same broker consult/seed pair as resolveTargetInner's named-device
		// branch: the two ladders are parallel front doors to the same devices,
		// and a broker only one of them can use leaves every command on the
		// other paying the full post-quantum handshake per invocation.
		conn, brokerHit := (*grpcclient.AgentConnection)(nil), false
		// dialled is the endpoint conn actually reached: addr, unless a
		// fallback substituted another connection ("" then).
		dialled := addr
		// pinKey is derived once, by resolveDeviceAddress, and every dial
		// below — the broker, the ladder and each of its retries — and the pin
		// check after them use it: a key derived again mid-connect can differ
		// once a local VM starts or stops (see recheckDialPinKey).
		if !cfg.disableSessionBroker {
			conn, brokerHit = connectPinnedSessionKeyed(ctx, addr, pinKey)
		}
		if brokerHit {
			// A broker hit passed a live health probe — a proof-of-life exit
			// that must refresh the discovery/LKG entry like any other.
			cliDial.CacheConnectSuccess(addr, conn)
		} else {
			conn, dialled, err = connectToAgentDirect(ctx, cfg, hostname, addr, pinKey)
			if err != nil {
				return nil, err
			}
		}
		// WDY-1149: verify the device that answered is still the same device, in
		// the same organisation and cloud, that was pinned under this name (and
		// pin it on first use).
		//
		// This runs BEFORE the update check on purpose: that check can offer to
		// upload an agent binary, which must never happen against a device whose
		// identity we are about to reject.
		//
		// The typed address goes with it: a running VM reached at its typed
		// 127.0.0.1 forward, judged as vm:<name>, also records its identity
		// under the bare 127.0.0.1 key main pinned that address under (see
		// typedVMBarePinKey). A substituted connection was never dialled there.
		//
		// First, the key is derived again: a VM that started or stopped while
		// this connected would be judged under a key its dial was not made
		// under. Nothing is recorded or marked for such a connection.
		if keyErr := cliDial.RecheckDialPinKey(addr, pinKey); keyErr != nil {
			conn.Close()
			return nil, keyErr
		}
		if pinErr := enforceDevicePinAt(pinKey, dialled, conn); pinErr != nil {
			conn.Close()
			return nil, pinErr
		}
		markTypedVMConnection(conn, pinKey, dialled)
		if !cfg.suppressProvisioningHint {
			suggestProvisioning(conn)
		}
		if !cfg.suppressUpdateCheck {
			var updateErr error
			conn, updateErr = checkAndOfferUpdateFn(ctx, conn)
			if updateErr != nil {
				return nil, updateErr
			}
		}
		if !brokerHit && !cfg.disableSessionBroker {
			startPinnedSession(addr, conn)
		}
		return conn, nil
	}

	// No device configured — fall back to interactive picker.
	if cfg.nonInteractive || jsonOutput {
		return nil, commandErrorf(errNoDevice, "%s", noDeviceMessage)
	}

	target, pickErr := pickDevice(ctx, cfg.excludeProviderKeys, cfg.includeBluetooth, cfg.suppressUpdateCheck, cfg.disablePickerEnroll)
	if pickErr != nil {
		return nil, pickErr
	}

	return connectFromSelectedDevice(target, cfg)
}

// connectToAgentDirect is connectToAgent's named-device dial with its recovery
// ladder, split out so the broker consult above stays readable. dialled is the
// endpoint the connection reached —
// addr for the ladder and its retries, "" when the USB-direct fallback
// substituted a connection that never touched addr. pinKey is the key the
// caller derived once for addr and judges the connection under: the ladder
// and every retry dial under it too.
func connectToAgentDirect(ctx context.Context, cfg resolveConfig, hostname, addr, pinKey string) (_ *grpcclient.AgentConnection, dialled string, _ error) {
	dialled = addr
	provisionedMTLS := deferProvisionedMTLSCheck(ctx, addr)
	conn, connErr := connectResolvedAgentKeyed(ctx, hostname, addr, pinKey, provisionedMTLS)
	if cfg.readOnlyMonitoring {
		// Monitoring must report connection errors without clock changes,
		// certificate-refresh prompts, or a picker that can select another device.
		if connErr != nil {
			return nil, "", connErr
		}
		return conn, dialled, nil
	}
	if connErr != nil {
		if stopConnectionRecovery(connErr) {
			return nil, "", connErr
		}
		retriedConn, connErr, retried := retryOnHandshakeTimeout(ctx, connErr, func() (*grpcclient.AgentConnection, error) {
			return connectResolvedAgentKeyed(ctx, hostname, addr, pinKey, provisionedMTLS)
		})
		// retryOnHandshakeTimeout hands back the freshest error it saw, so a
		// retry that revealed a more specific failure (e.g. a cert rejection)
		// now drives the branches below instead of the original timeout.
		if retried {
			conn = retriedConn
		} else {
			conn, connErr = recoverAgentConnection(ctx, recoveryDeviceName(hostname, addr), cfg.nonInteractive, connErr, func() (*grpcclient.AgentConnection, error) {
				return connectResolvedAgentKeyed(ctx, hostname, addr, pinKey, provisionedMTLS)
			})
		}
		if connErr == nil {
			return conn, dialled, nil
		}
		if ctx.Err() != nil || stopConnectionRecovery(connErr) || errors.Is(connErr, agentdial.ErrProvisionedAgentUnauthorized) {
			return nil, "", connErr
		} else if usbConn, ok := usbDirectFallback(ctx, hostname); ok {
			// The stored address is unreachable but the same device (verified
			// by hostname) is on USB — use it directly. It is not the address
			// that was asked for, so it is never treated as the typed one. It
			// is still the device that was asked for, and the caller judges
			// it under pinKey (see keepAsRequestedDevice).
			keepAsRequestedDevice(usbConn, pinKey)
			conn, dialled = usbConn, ""
		} else {
			return nil, "", connErr
		}
	}
	return conn, dialled, nil
}

// markTypedVMConnection names the VM behind a direct connection judged under a
// VM's key — a typed 127.0.0.1 address of a running VM's forward — so the
// connection is handled as the vm:<name> alias's is: a reconnect after an
// agent update goes through connectSimulatorAgent (by name, re-aimed at the
// VM's agent forward and pin-checked as the VM) rather than re-dialling
// conn.Addr, and the VM-aware steps (userVMForConnection, a managed robot's
// app config) treat it as that VM. dialled "" (a substituted connection) is
// never marked; a vm:<name> key never takes one (see usbDirectFallback).
func markTypedVMConnection(conn *grpcclient.AgentConnection, pinKey, dialled string) {
	if conn == nil || dialled == "" {
		return
	}
	if name, ok := strings.CutPrefix(pinKey, agentdial.VMDeviceIDPrefix); ok && name != "" {
		conn.SimulatorName = name
	}
}

// keepAsRequestedDevice makes usbConn — a connection the USB-direct fallback
// substituted for a named device's own address — the requested device's
// connection, which is what the front door then judges it as. The fallback
// dialled it under the USB address's own key, so it arrives carrying that key
// and that key's answer to "is there a saved identity?" (normally none). Both
// are about the wrong name, so before the pin check:
//
//   - DevicePinKey becomes pinKey. A reconnect after an agent or OS update is
//     made under the key the connection carries; under the USB address's it
//     would accept any enrolled board on the cable.
//   - NoSavedIdentity is cleared when pinKey has a saved identity. The pin
//     check compares the device with that identity, so this is not a first
//     contact and must not be announced as one. "Saved" is the ladder's own
//     reading (see dialTarget.pinned).
//
// The mark is only ever cleared, and never for a plaintext connection. Nothing
// authenticated that peer, whatever is saved: a saved name refuses it (see
// challengeUnprovisionedDevice), and for an unsaved one it must stay marked so
// Wi-Fi credentials still need consent (see AgentConnection.UnverifiedPlaintext).
func keepAsRequestedDevice(usbConn *grpcclient.AgentConnection, pinKey string) {
	usbConn.DevicePinKey = pinKey
	if !usbConn.NoSavedIdentity || !usbConn.IsMTLS {
		return
	}
	if _, _, saved := cliDial.GoverningPin(pinKey); saved {
		usbConn.NoSavedIdentity = false
	}
}

// connectFromSelectedDevice converts a SelectedDevice from the picker into a
// gRPC AgentConnection. Returns an error if the selected device does not
// support gRPC.
func connectFromSelectedDevice(target *SelectedDevice, cfg resolveConfig) (*grpcclient.AgentConnection, error) {
	if target.Agent != nil {
		if pinErr := enforceSelectedDevicePin(target); pinErr != nil {
			return nil, pinErr
		}
		if !cfg.suppressProvisioningHint {
			suggestProvisioning(target.Agent)
		}
		return target.Agent, nil
	}

	// The user picked a Bluetooth device — connectToAgent only supports gRPC.
	// Callers that support BLE should use resolveTarget() instead.
	if target.Bluetooth != nil {
		return nil, fmt.Errorf("selected device (%s) is a Bluetooth device; this command requires a LAN connection. Use 'wendy device wifi connect' which supports BLE", target.Bluetooth.DisplayName)
	}

	// The user picked a non-gRPC device (e.g. external provider) which
	// doesn't support agent commands like wifi/apps/hardware.
	if target.External != nil {
		return nil, fmt.Errorf("selected device (%s) does not support this command; select a WendyOS LAN device instead", target.External.DisplayName)
	}

	return nil, fmt.Errorf("selected device does not support gRPC agent commands")
}

// enforceSelectedDevicePin applies the device pin to a picker selection, and
// closes the connection if it is refused.
//
// The dial ladder could not do this itself: the picker dials an address
// discovery handed it, so by the time a certificate arrives the only record of
// WHICH device the user chose is on the row they selected. A selection with no
// key is left unenforced rather than pinned under a substitute — pinning device
// A's certificate under device B's name is worse than not pinning at all,
// because it looks like enforcement while checking nothing.
func enforceSelectedDevicePin(target *SelectedDevice) error {
	if target == nil || target.Agent == nil || target.PinKey == "" {
		return nil
	}
	if err := enforceDevicePin(target.PinKey, target.Agent); err != nil {
		target.Agent.Close()
		target.Agent = nil
		return err
	}
	return nil
}

// pinKeyForLANDevice is the pin key for a picker row: the device's HOSTNAME.
//
// Not its DisplayName, which is the tempting choice and the wrong one. On
// WendyOS that is a Title-Cased friendly name from the `displayname` TXT record
// ("Agx Orin") built from the device name, while the hostname is "wendyos-" +
// that name ("wendyos-agx-orin.local") — one is not a transform of the other.
// Keying picker pins on the display name would file them where the --device
// path (which keys on the hostname, via pinKeyForAddr) never looks: the same device pinned twice under two names, each path blind to what
// the other recorded, with nothing in the config or the output to show for it.
// The hostname is also exactly what a user types for --device, which is what
// makes it the one name every path can agree on.
func pinKeyForLANDevice(d *models.LANDevice) string {
	if d == nil {
		return ""
	}
	return strings.TrimSpace(d.Hostname)
}

// connectPickedLANDevice connects to the LAN half of a picked device at addr
// and returns the selection, with the device pin enforced before anything else
// is done over that connection. d.LAN must be non-nil.
//
// The ordering is the whole point. checkAndOfferUpdate can prompt "Update the
// agent now?" and, on a yes, upload a wendy-agent binary and restart it — so it
// must not run against a device whose identity is about to be rejected. That is
// the invariant connectToAgent states for named targets, and the picker needs
// it just as badly: mDNS is unauthenticated, so the row the user clicked is a
// claim about which device answers there, not proof of it.
//
// A refusal is also not a reason to fall back to Bluetooth. The BLE fallback in
// the connect-error branch is for an UNPINNED device that did not answer at all;
// see blocksUnauthenticatedFallback for the two refusals that must never reach
// it, one of which arrives as a connect ERROR and so has to be recognised before
// the fallback, not after it.
//
// A device whose identity changed can no longer be re-pinned by picking it from
// the TUI: `wendy device unpin <host>` is the way back — a re-pin has to be an
// act aimed at a specific device, not a row in a list mDNS filled in.
func connectPickedLANDevice(ctx context.Context, d *models.DiscoveredDevice, addr string, suppressUpdateCheck bool) (*SelectedDevice, error) {
	if d.LAN != nil && d.LAN.Mesh {
		return connectMeshSelector(ctx, d.LAN.Hostname)
	}
	if name, matched, err := simulatorName(d.LAN.ID); err != nil {
		return nil, err
	} else if matched {
		// Re-resolve the live record; discovery may predate a port change.
		return connectSimulatorChoiceFn(ctx, &simulatorChoice{Name: name}, suppressUpdateCheck)
	}
	mtls := d.LAN.IsMTLS
	pinKey := pinKeyForLANDevice(d.LAN)
	if pinKey == "" {
		pinKey = cliDial.PinKeyForAddr(addr)
	}
	// Feed every interface the device was seen at to the ladder, not just addr:
	// a device the CLI can reach only over its USB link (WiFi on another net)
	// advertises both, and dialing addr alone (its unreachable WiFi IP) is what
	// made `device info/shell/pair` report a reachable device as unreachable.
	candidates := lanDialCandidates(ctx, *d.LAN)
	if isUnboundSetupSelection(ctx) {
		if target, handled, err := connectUnboundSetupTarget(ctx, pinKey, addr, candidates...); handled {
			return target, err
		}
	}
	dial := func() (*grpcclient.AgentConnection, error) {
		return connectAgentAtAddressKeyed(ctx, addr, pinKey, func() bool { return mtls }, candidates...)
	}
	conn, err := dial()
	if err != nil && monitoringPickerTimeout(ctx) == 0 && !stopConnectionRecovery(err) {
		// A picked device that rejects our certificate gets the same clock
		// recovery as a named one: before this, a device chosen in the picker
		// went straight to "TLS authentication failed" with no time proof.
		// An expired login is renewed instead. The monitoring picker reports
		// the failure without recovery. Recovery declines identity refusals.
		// A pinned peer that rejects our certificate can also report a pinned
		// refusal, so filtering on blocksUnauthenticatedFallback here would
		// skip the case that needs the time proof.
		conn, err = recoverRejectedHandshake(ctx, recoveryDeviceName(pinKey, addr), err, dial)
	}
	if err != nil {
		// A profile read failure or authentication refusal must not retry a peer
		// over a different transport. BLE independently requires its saved
		// selected-name binding too.
		if agentdial.BlocksUnauthenticatedFallback(err) {
			return nil, err
		}
		// The device answered and refused an expired login. Bluetooth would
		// present the same credentials over a path that explains less.
		if agentdial.ExpiredLoginFrom(err) != nil {
			return nil, err
		}
		// A cancelled command isn't a failed LAN attempt either. Clock
		// recovery can wait ~10 s, and Ctrl-C during it must end the command,
		// not go on to a Bluetooth connect.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// LAN failed — fall back to BLE if available.
		if d.Bluetooth != nil {
			return &SelectedDevice{Bluetooth: d.Bluetooth}, nil
		}
		return nil, err
	}

	picked := &SelectedDevice{Agent: conn, PinKey: pinKeyForLANDevice(d.LAN)}
	if pinErr := enforceSelectedDevicePin(picked); pinErr != nil {
		return nil, pinErr
	}
	if !suppressUpdateCheck {
		updatedConn, updateErr := checkAndOfferUpdateFn(ctx, picked.Agent)
		if updateErr != nil {
			return nil, updateErr
		}
		picked.Agent = updatedConn
	}
	return picked, nil
}

// connectWithAutoTLS tries to connect using mTLS if the CLI has auth certs,
// falling back to plaintext if no certs are available or all mTLS attempts fail.
// It tries each stored certificate in order so that both production and local
// pki-core certs are attempted.
//
// If every mTLS probe fails with a TLS handshake error, the plaintext fallback
// is skipped and the TLS error is returned with a diagnostic hint. This prevents
// the misleading "connection refused" from the plaintext port masking the real
// cause (e.g. clock skew causing "certificate not yet valid").
func connectWithAutoTLS(ctx context.Context, plaintextAddr string) (*grpcclient.AgentConnection, error) {
	conn, _, err := cliDial.Connect(ctx, plaintextAddr)
	return conn, err
}

// provisionedAgentAdvertisedMTLS takes a short pre-connection LAN discovery
// snapshot and checks whether the target address was already advertised as an
// mTLS-only agent.
//
// This is a PHRASING HINT FOR ERROR MESSAGES ONLY and must never be used as a
// guard. What it reports comes from the device's own mDNS TXT records, which
// whoever answered the address controls — so "it didn't advertise mTLS" is not
// evidence that plaintext is safe. The rule that actually withholds the
// plaintext rung is dialTarget.pinned, which rests on the pin state resolved
// for this dial (see dialAgentLadderWithCerts). This snapshot is also not
// refreshed after a failed connection attempt.
func provisionedAgentAdvertisedMTLS(ctx context.Context, plaintextAddr string) bool {
	return provisionedAgentAdvertisedMTLSVia(ctx, discoverLANDevices, plaintextAddr)
}

// provisionedAgentAdvertisedMTLSVia is provisionedAgentAdvertisedMTLS with the
// discovery hook passed in rather than read from the package variable.
//
// deferProvisionedMTLSCheck runs this browse on a goroutine that outlives the
// call that started it, so reading the seam in here would read it at an
// unpredictable time — which races any test that restores the seam in
// t.Cleanup while the browse is still in flight. Callers snapshot the hook on
// their own goroutine and hand it over instead.
func provisionedAgentAdvertisedMTLSVia(ctx context.Context, discover func(context.Context, time.Duration) ([]models.LANDevice, error), plaintextAddr string) bool {
	devices, err := discover(ctx, agentdial.ProvisionedAgentMetadataDiscoveryTimeout)
	if err != nil {
		return false
	}
	return provisionedAgentAdvertisedMTLSInSnapshot(plaintextAddr, devices)
}

func provisionedAgentAdvertisedMTLSInSnapshot(plaintextAddr string, devices []models.LANDevice) bool {
	for _, dev := range devices {
		if !dev.IsMTLS {
			continue
		}
		for _, candidate := range lanAgentAddresses(dev) {
			if sameAgentAddress(plaintextAddr, candidate) {
				return true
			}
		}
	}
	return false
}

func sameAgentAddress(a, b string) bool {
	aHost, aPort, aErr := net.SplitHostPort(a)
	bHost, bPort, bErr := net.SplitHostPort(b)
	if aErr != nil || bErr != nil {
		return a == b
	}
	return aPort == bPort && normalizeAgentHost(aHost) == normalizeAgentHost(bHost)
}

func normalizeAgentHost(host string) string {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().String()
	}
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// suggestProvisioning prints a hint when the connection is not using mTLS,
// nudging the user to provision the device.
func suggestProvisioning(conn *grpcclient.AgentConnection) {
	if conn.IsMTLS || jsonOutput {
		return
	}
	fmt.Fprintf(terminaloutput.Stderr, "Hint: connected without mTLS. Run 'wendy device setup' to provision this device.\n")
}

// updateCheckTTL bounds how often checkAndOfferUpdate probes the agent. Within
// this window of a prior "agent is current" result, the probe (a gRPC
// round-trip that otherwise sits on the deploy hot path) is skipped entirely.
const updateCheckTTL = 6 * time.Hour

// updateCheckMarkerPath returns the per-host marker file recording the last time
// the agent was confirmed current. The CLI version is part of the key so that
// upgrading the CLI forces a fresh check immediately.
func updateCheckMarkerPath(host string) string {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	key := sha256.Sum256([]byte(host + "\x00" + version.Version))
	return filepath.Join(cacheDir, "wendy", "update-check", hex.EncodeToString(key[:])+".json")
}

// updateCheckRecentlyPassed reports whether the agent at host was confirmed
// current within updateCheckTTL, in which case the version probe can be skipped.
func updateCheckRecentlyPassed(host string) bool {
	path := updateCheckMarkerPath(host)
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return time.Since(info.ModTime()) < updateCheckTTL
}

// markUpdateCheckPassed records that the agent at host is current as of now.
func markUpdateCheckPassed(host string) {
	path := updateCheckMarkerPath(host)
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(path, []byte("{}"), 0o644)
}

// checkAndOfferUpdate probes the agent version and, when the agent is behind
// the CLI, either warns (non-interactive) or prompts [Y/n] (interactive). If
// the user accepts, it downloads the latest release, uploads it, and waits for
// the agent to restart, returning a fresh connection. On decline, or if the
// upload fails, the original conn is returned unchanged. If the upload succeeds
// but the agent does not come back, conn is closed and an error is returned.
func checkAndOfferUpdate(ctx context.Context, conn *grpcclient.AgentConnection) (*grpcclient.AgentConnection, error) {
	if jsonOutput {
		return conn, nil
	}
	// Skip the probe when this agent was confirmed current within updateCheckTTL.
	// This keeps the gRPC round-trip off the deploy hot path on repeat runs.
	if updateCheckRecentlyPassed(conn.Host) {
		return conn, nil
	}
	resp, ok := conn.CachedAgentVersion()
	if !ok {
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		var err error
		resp, err = conn.AgentService.GetAgentVersion(probeCtx, &agentpb.GetAgentVersionRequest{})
		cancel()
		if err != nil {
			return conn, nil
		}
		conn.CacheAgentVersion(resp)
	}

	agentVer := resp.GetVersion()
	// Dev CLI builds skip the update check entirely.
	if version.IsDev(version.Version) {
		markUpdateCheckPassed(conn.Host)
		return conn, nil
	}
	// A dev agent build is running intentionally — never offer to replace it
	// with a stable release (dev is treated as the latest version).
	if version.IsDev(agentVer) {
		markUpdateCheckPassed(conn.Host)
		return conn, nil
	}
	// Unknown agent version — skip to avoid spurious update prompts.
	if agentVer == "" {
		markUpdateCheckPassed(conn.Host)
		return conn, nil
	}
	if version.CompareVersions(version.Version, agentVer) <= 0 {
		markUpdateCheckPassed(conn.Host)
		return conn, nil
	}

	if !isInteractiveTerminal() {
		fmt.Fprintf(terminaloutput.Stderr, "Warning: agent is behind the CLI (agent: %s, CLI: %s). Run 'wendy device update' to update.\n", agentVer, version.Version)
		return conn, nil
	}
	warn := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214"))

	fmt.Fprintf(terminaloutput.Stderr, warn.Render("Agent is behind the CLI (agent: %s, CLI: %s).")+"\n", agentVer, version.Version)
	if !confirmFn("Update the agent now?") {
		return conn, nil
	}

	arch := resp.GetCpuArchitecture()
	osName := resp.GetOs()

	sha, err := performAgentUpdate(ctx, conn, osName, arch, false)
	if err != nil {
		fmt.Fprintf(terminaloutput.Stderr, "Update failed: %v\nContinuing with existing connection.\n", err)
		return conn, nil
	}

	conn.Close()

	fmt.Fprintf(terminaloutput.Stderr, "Waiting for agent to restart...\n")
	reconnect := func(ctx context.Context) (*grpcclient.AgentConnection, error) {
		return reconnectAgentAfterRestart(ctx, conn)
	}
	return confirmAgentAfterRestart(ctx, resp.GetSupervision() != nil, reconnect, sha, terminaloutput.Stderr)
}

// checkAndOfferUpdateFn is a seam over checkAndOfferUpdate. It exists for tests
// that must prove the update check was NOT reached: it can upload and restart a
// wendy-agent binary, so "did this run?" is a security assertion about the
// identity gates that precede it, not an implementation detail.
var checkAndOfferUpdateFn = checkAndOfferUpdate

// performAgentUpdate downloads the latest release for the given osName/arch and
// uploads it to conn, returning its sha256. Pass nightly=true to fetch the
// latest prerelease instead of stable. The agent will restart after this
// returns successfully.
func performAgentUpdate(ctx context.Context, conn *grpcclient.AgentConnection, osName, arch string, nightly bool) (string, error) {
	if arch == "" {
		return "", fmt.Errorf("device did not report CPU architecture")
	}
	fmt.Fprintf(terminaloutput.Stderr, "Fetching agent for %s...\n", agentupgrade.PlatformLabel(osName, arch))
	binaryData, resolvedVer, source, err := resolveAgentArtifact(ctx, osName, arch, nightly)
	if err != nil {
		return "", fmt.Errorf("resolving agent binary: %w", err)
	}
	fmt.Fprintf(terminaloutput.Stderr, "Downloaded agent %s (from %s)\n", resolvedVer, source)

	h := sha256.Sum256(binaryData)
	sha256Hash := hex.EncodeToString(h[:])

	fmt.Fprintf(terminaloutput.Stderr, "Uploading to device...\n")
	return sha256Hash, deviceUpdateUpload(ctx, conn.AgentService, binaryData, sha256Hash)
}

// waitForAgentRestart polls addr with connectWithAutoTLS until the agent answers
// GetAgentVersion or 60 s elapse, and gives up at once if a different device
// answers (an identity refusal). Returns a fresh connection on success. This
// flat 60 s already covers the Mac agent's slower unzip/codesign-verify/relaunch
// restart (see agentupgrade.RestartTimeoutFor for the equivalent OS-aware
// timeout used by `device update`'s own restart wait), so no OS-specific
// branching is needed here.
func waitForAgentRestart(ctx context.Context, addr string) (*grpcclient.AgentConnection, error) {
	return waitForAgentRestartKeyed(ctx, addr, "")
}

func waitForAgentRestartKeyed(ctx context.Context, addr, pinKey string) (*grpcclient.AgentConnection, error) {
	deadline := time.Now().Add(60 * time.Second)
	time.Sleep(time.Second) // give the agent a moment to begin shutdown
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		conn, _, err := cliDial.ConnectKeyed(ctx, addr, pinKey)
		if err != nil {
			// A different device answered. Asking it again until the deadline
			// would only bury the refusal — and the unpin it names — under
			// "timed out waiting for agent to restart".
			if errors.Is(err, agentdial.ErrDeviceIdentityRefused) || errors.Is(err, certs.ErrExpectedDeviceIdentity) {
				return nil, err
			}
			time.Sleep(time.Second)
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		resp, probeErr := conn.AgentService.GetAgentVersion(probeCtx, &agentpb.GetAgentVersionRequest{})
		cancel()
		if probeErr == nil {
			conn.CacheAgentVersion(resp)
			return conn, nil
		}
		conn.Close()
		time.Sleep(time.Second)
	}
	return nil, fmt.Errorf("timed out waiting for agent to restart")
}

func loadCLICert() *config.CertificateInfo {
	auth := loadCLIAuth()
	if auth == nil {
		return nil
	}
	cert := auth.ConnectionCertificate()
	return &cert
}

func loadCLIAuth() *config.AuthConfig {
	cfg, err := config.Load()
	if err != nil || len(cfg.Auth) == 0 {
		return nil
	}
	for _, auth := range cfg.Auth {
		if len(auth.Certificates) > 0 {
			return &auth
		}
	}
	return nil
}

// findCertByOrgID returns the first CertificateInfo across all auth entries
// whose OrganizationID matches orgID, or nil if none is found.
func findCertByOrgID(authEntries []config.AuthConfig, orgID int) *config.CertificateInfo {
	for i := range authEntries {
		for j := range authEntries[i].Certificates {
			if authEntries[i].Certificates[j].OrganizationID == orgID {
				return &authEntries[i].Certificates[j]
			}
		}
	}
	return nil
}

// attemptBLEConnect builds a TLS config and connects to device using the
// given certificate info and pin store.
func attemptBLEConnect(device *models.BluetoothDevice, cert config.CertificateInfo, pins certs.PinChecker) (*ble.AgentClient, error) {
	tlsCfg, err := bleAgentTLSConfig(device, cert, pins)
	if err != nil {
		return nil, err
	}
	return ble.ConnectAgent(device, tlsCfg)
}

func bleAgentTLSConfig(device *models.BluetoothDevice, cert config.CertificateInfo, pins certs.PinChecker) (*tls.Config, error) {
	if device == nil {
		return nil, certs.ErrExpectedDeviceIdentity
	}
	// The advertised name selects an existing local binding only; it cannot
	// supply an identity. With no binding this is a first contact, checked as
	// the LAN dial checks one: the chain, a device identity, the legacy org,
	// any saved key, and the sign-in's tenant. The device decides whether it
	// accepts this user.
	target := cliDial.NewTarget(device.HostKey(), "")
	if target.Err() != nil {
		return nil, target.Err()
	}
	expected := target.Expected
	keyPEM, err := cert.PrivateKeyPEM()
	if err != nil {
		return nil, fmt.Errorf("loading client key: %w", err)
	}
	tlsCfg, err := ble.NewClientTLSConfig(cert.PemCertificate, keyPEM, certs.ServerVerifyOpts{
		ChainPEM:         cert.PemCertificateChain,
		ExpectedOrgID:    int32(cert.OrganizationID),
		ExpectedIdentity: expected,
		FirstContact:     expected == nil,
		PinStore:         pins,
	})
	if err != nil {
		return nil, fmt.Errorf("building BLE TLS config: %w", err)
	}
	if tenant := cert.TenantUUID(); expected == nil && tenant != "" {
		// The LAN front doors refuse a device from another tenant after
		// connecting (observeDeviceIdentity); Bluetooth has no such step.
		verify := tlsCfg.VerifyConnection
		tlsCfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if err := verify(cs); err != nil {
				return err
			}
			if id, ok, err := certs.IdentityFromCert(cs.PeerCertificates[0]); err != nil || !ok || id.TenantUUID != tenant {
				return fmt.Errorf("Bluetooth device %q does not belong to your sign-in's tenant", device.DisplayName)
			}
			return nil
		}
	}
	return tlsCfg, nil
}

// connectBLEAgent connects to device via BLE mTLS, automatically retrying
// with the matching cert if the device belongs to a different org than the
// default auth session.
func connectBLEAgent(device *models.BluetoothDevice) (*ble.AgentClient, error) {
	auth := loadCLIAuth()
	if auth == nil || len(auth.Certificates) == 0 {
		return nil, classifyCommandError(config.ErrNotLoggedIn, fmt.Errorf("not logged in; run 'wendy auth login' to authenticate"))
	}
	pins := agentdial.OpenPinStore()
	cert := auth.ConnectionCertificate()

	// Best-effort time sync before mTLS handshake — gives the device a chance
	// to advance its clock before we attempt the TLS handshake.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	timeproof.BroadcastTime(ctx) //nolint:errcheck
	cancel()

	client, err := attemptBLEConnect(device, cert, pins)
	if err == nil {
		noteBLEFirstContact(device)
		return client, nil
	}

	var mismatch *certs.OrgMismatchError
	if !errors.As(err, &mismatch) {
		return nil, err
	}

	// The device belongs to a different org. Search all auth entries.
	cfg, cfgErr := config.Load()
	if cfgErr != nil {
		return nil, fmt.Errorf("device belongs to org %s but could not load config to find matching certificate: %w", agentdial.OrgLabel("", mismatch.Got), cfgErr)
	}
	alt := findCertByOrgID(cfg.Auth, int(mismatch.Got))
	if alt == nil {
		return nil, fmt.Errorf("device belongs to org %s; authenticate for that org with 'wendy auth login'", agentdial.OrgLabel("", mismatch.Got))
	}
	client, err = attemptBLEConnect(device, *alt, pins)
	if err == nil {
		noteBLEFirstContact(device)
	}
	return client, err
}

// noteBLEFirstContact prints the first-contact notice for a Bluetooth device
// with no saved identity.
func noteBLEFirstContact(device *models.BluetoothDevice) {
	if cliDial.ExpectedIdentityFor(device.HostKey()) == nil {
		noteNoSavedIdentityName(device.DisplayName, true)
	}
}

// resolveOption configures resolveTarget behaviour.
type resolveOption func(*resolveConfig)

type resolveConfig struct {
	excludeProviderKeys      map[string]bool
	includeBluetooth         bool
	suppressProvisioningHint bool
	suppressUpdateCheck      bool
	nonInteractive           bool
	device                   string
	disableSessionBroker     bool
	disablePickerEnroll      bool
	readOnlyMonitoring       bool
	enrollmentTrustRecovery  bool
	knownCloudLookup         *knownCloudLookup
}

var (
	connectSessionBrokerFn = sessionbroker.Connect
	startSessionBrokerFn   = sessionbroker.Start
)

// connectPinnedSession consults the session broker for addr — the normalized
// host:port the caller is about to dial. The broker key is that full endpoint,
// never just the host: two agents can share a hostname on different ports (a
// dev agent pushed beside the production one), present the SAME asset
// certificate, and still be different endpoints — so the identity check alone
// cannot tell them apart, and a host-keyed broker would route an explicit
// :51000 request to whichever agent a previous default-port command brokered.
// The pin lookup, by contrast, is host-keyed on purpose — identity is a
// property of the device, not of the port it answers on — except for a running
// local VM's own 127.0.0.1 forward, which is keyed as that VM (see
// pinKeyForAddr).
func connectPinnedSession(ctx context.Context, addr string) (*grpcclient.AgentConnection, bool) {
	return connectPinnedSessionKeyed(ctx, addr, cliDial.PinKeyForAddr(addr))
}

// connectPinnedSessionKeyed is connectPinnedSession for a front door that
// already derived addr's pin key, so the broker's expected identity comes from
// the same pin the connection is then judged under.
func connectPinnedSessionKeyed(ctx context.Context, addr, pinKey string) (*grpcclient.AgentConnection, bool) {
	// The GOOS check lives here as well as in sessionbroker.Connect: bailing
	// only inside Connect would still charge Windows the expectedIdentityFor
	// config read on every invocation, for a feature it never uses.
	if runtime.GOOS == "windows" {
		return nil, false
	}
	expected := cliDial.ExpectedIdentityFor(pinKey)
	if expected == nil {
		return nil, false
	}
	conn, err := connectSessionBrokerFn(ctx, addr, *expected)
	return conn, err == nil && conn != nil
}

func startPinnedSession(addr string, conn *grpcclient.AgentConnection) {
	// The current invocation already has a verified connection. Broker startup
	// is an optimization for the next invocation and must never affect this one.
	// Same endpoint key as connectPinnedSession, or the next consult misses.
	_ = startSessionBrokerFn(addr, conn)
}

// DisableSessionBroker forces a fresh device transport. Watch already retains
// one connection for its whole lifetime, so routing it through the short-lived
// cross-process broker adds a hop without avoiding any setup.
func DisableSessionBroker() resolveOption {
	return func(c *resolveConfig) { c.disableSessionBroker = true }
}

// SelectDevice makes device selection an explicit property of this resolve
// call. It is primarily useful for nested connections (for example, resolving
// a build host while a run command remains connected to its target) where
// temporarily mutating the package-global --device value would race with other
// in-flight commands.
func SelectDevice(device string) resolveOption {
	return func(c *resolveConfig) {
		c.device = strings.TrimSpace(device)
	}
}

// SuppressUpdateCheck prevents connectToAgent from running the automatic
// agent-version check. Use this for commands that manage updates explicitly
// (e.g. "wendy device update") to avoid a double-prompt.
func SuppressUpdateCheck() resolveOption {
	return func(c *resolveConfig) {
		c.suppressUpdateCheck = true
	}
}

// SuppressProvisioningHint prevents connectToAgent from printing the
// "run 'wendy device setup'" hint when connected without mTLS.
func SuppressProvisioningHint() resolveOption {
	return func(c *resolveConfig) {
		c.suppressProvisioningHint = true
	}
}

// SuppressPickerEnroll hides enrollment when the command enrolls the device itself.
func SuppressPickerEnroll() resolveOption {
	return func(c *resolveConfig) { c.disablePickerEnroll = true }
}

// NonInteractive prevents device pickers and certificate-refresh confirmations.
// Without an explicit device, it returns an error instead of opening a TTY.
func NonInteractive() resolveOption {
	return func(c *resolveConfig) {
		c.nonInteractive = true
	}
}

// IncludeBluetooth opts a command into BLE discovery: the picker runs a BLE
// scan, offers BLE-only devices, and resolveTarget may hand back a
// SelectedDevice with only Bluetooth set.
//
// BLE is opt-in because reaching a device over BLE needs explicit handling in
// the caller (see connectBLEAgent and the ble.AgentClient command set, which
// covers only wifi/apps/hardware/version). A command that has no BLE code path
// must not offer BLE devices in its picker — the user would pick one only to be
// told the command can't use it. Pass this only from commands that branch on
// target.Bluetooth.
func IncludeBluetooth() resolveOption {
	return func(c *resolveConfig) {
		c.includeBluetooth = true
	}
}

// ExcludeProviders prevents the named provider keys from appearing in the
// interactive device picker.
func ExcludeProviders(keys ...string) resolveOption {
	return func(c *resolveConfig) {
		for _, k := range keys {
			c.excludeProviderKeys[k] = true
		}
	}
}

// resolveTarget resolves the target device and, for agent connections,
// best-effort corrects a lagging device clock before the caller operates on it
// (issue #1171). This is the single funnel every command uses to obtain a
// device, so the clock fix applies to info, run, deploy, ros2 bag, etc.
func resolveTarget(ctx context.Context, opts ...resolveOption) (*SelectedDevice, error) {
	known := &knownCloudLookup{}
	innerOpts := append(slices.Clip(opts), recordKnownCloudLookup(known))
	resolve := func() (*SelectedDevice, error) {
		known.err = nil
		return resolveTargetInner(ctx, innerOpts...)
	}
	sel, err := resolve()
	for range 2 {
		retry, confirmErr := acceptChangedIdentity(err, resolveOptionsNoIdentityPrompt(opts))
		if !retry {
			err = confirmErr
			break
		}
		sel, err = resolve()
	}
	if err != nil {
		device := resolveOptionsDevice(opts)
		if device == "" {
			device = deviceFlag
		}
		if known.err != nil {
			// Cloud already failed to reach this pinned name before the local
			// path ran. Its answer names the next useful action.
			if localMissDefersToCloud(ctx, device, err) {
				err = &cloudNameResolutionError{known.err}
			}
		} else if conn, cloudErr, attempted := connectUnresolvedCloudName(ctx, device, err, opts...); attempted {
			err = cloudErr
			if err == nil {
				sel = &SelectedDevice{Agent: conn}
			}
		}
	}
	if err != nil {
		return nil, err
	}
	noteEnvDevice(resolveOptionsDevice(opts))
	if sel != nil && sel.Agent != nil {
		maybeFixClock(ctx, sel.Agent)
	}
	return sel, nil
}

// dialAgentSocketIfSet returns a connection to the local agent unix socket when
// WENDY_AGENT_SOCKET is set — the admin-entitled on-device container case, where
// the socket is bind-mounted in and there is no device PKI / discovery to do. It
// reports ok=true whenever the env var is set (even if the dial errors), so
// callers short-circuit ALL discovery/mTLS logic rather than falling through to
// mDNS. The socket is the entire trust boundary (see the admin entitlement).
func dialAgentSocketIfSet(ctx context.Context) (conn *grpcclient.AgentConnection, ok bool, err error) {
	sock := os.Getenv("WENDY_AGENT_SOCKET")
	if sock == "" {
		return nil, false, nil
	}
	conn, err = grpcclient.ConnectUnix(ctx, sock)
	return conn, true, err
}

// resolveTargetInner inspects the --device flag and returns either an external
// provider device or falls back to the gRPC agent connection. If no device
// is specified and no default is configured, an interactive device picker
// is presented.
var pickTargetDeviceFn = pickDevice

func resolveTargetInner(ctx context.Context, opts ...resolveOption) (*SelectedDevice, error) {
	cfg := resolveConfig{excludeProviderKeys: make(map[string]bool)}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.enrollmentTrustRecovery {
		ctx = withUnboundSetupSelection(ctx)
	}
	ctx = robotRuntimePromptContext(ctx, cfg.nonInteractive)

	// An admin-entitled on-device container reaches the agent over its local
	// unix socket; skip all discovery/selection when WENDY_AGENT_SOCKET is set.
	if conn, ok, err := dialAgentSocketIfSet(ctx); ok {
		if err != nil {
			return nil, err
		}
		return &SelectedDevice{Agent: conn}, nil
	}

	if cloudCfg, ok := cloudDeviceConfigFromContext(ctx); ok {
		deviceName := cloudCfg.DeviceName
		if cfg.device != "" {
			deviceName = cfg.device
		}
		conn, err := connectToCloudAgent(ctx, cloudCfg.CloudGRPC, deviceName, cloudCfg.BrokerURL)
		if err != nil {
			return nil, err
		}
		return &SelectedDevice{Agent: conn}, nil
	}

	device := cfg.device
	if device == "" {
		device = deviceFlag
	}

	// Before provider discovery: a dotless name would otherwise spin up every
	// provider (findDeviceByID) before being dialled as 283:50051.
	if err := rejectNumericDeviceName(device); err != nil {
		return nil, err
	}

	rt := phaseTimer()

	if picked, matched, err := connectNamedDeviceSelector(ctx, device, cfg.suppressUpdateCheck); matched {
		return picked, err
	}

	// Check if the device flag matches a known provider key.
	if device != "" {
		if p := providers.ProviderForKey(device); p != nil {
			return explicitProviderDevice(ctx, p)
		}
	}

	if selected, matched, err := connectKnownCloudName(ctx, device, cfg); matched {
		return selected, err
	} else if err != nil && cfg.knownCloudLookup != nil {
		cfg.knownCloudLookup.err = err
	}

	// Check if the device flag matches a discovered device ID (e.g.
	// "adb:emulator-5554"). Skip this for anything that looks like a network
	// address — a ".local" mDNS name, hostname, or IP all contain a "." (or
	// "[" for IPv6) — because provider IDs are short dotless tokens and the
	// discovery loop here spins up every provider (e.g. the adb server), costing
	// seconds. Lite IDs contain serial paths, which can include dots on macOS.
	// A WendyOS agent address falls through to the gRPC connect below.
	if device != "" && (strings.HasPrefix(device, "wendy-lite:") || (!strings.Contains(device, ".") && !strings.HasPrefix(device, "["))) {
		if sel := findDeviceByIDFn(ctx, device); sel != nil {
			return sel, nil
		}
		if strings.HasPrefix(device, "wendy-lite:") {
			return nil, fmt.Errorf("Wendy Lite device %q was not found; check its connection or use 'wendy discover'", device)
		}
	}
	rt("  ↳ findDeviceByID (provider discovery)")

	// If a device hostname was given, connect via gRPC (with mTLS if authenticated).
	if device != "" {
		addr := device
		if _, _, splitErr := net.SplitHostPort(device); splitErr != nil {
			addr = agentdial.HostPort(device, agentdial.DefaultPort)
		}
		// A running VM's mTLS forward is dialled, and keyed, as the VM — the
		// same address resolveDeviceAddress gives connectToAgent.
		addr = cliDial.VMForwardDialAddr(addr)
		// Same pin key as connectToAgent's: the host of the address dialled, via
		// the same pinKeyForAddr the ladder uses. resolveTarget reaches devices
		// connectToAgent never sees, and an unchecked path is the whole attack.
		// It is derived once, before dialling: the broker, the ladder, each of
		// its retries and the pin check below all use it (see
		// recheckDialPinKey).
		pinKey := cliDial.PinKeyForAddr(addr)
		if isUnboundSetupSelection(ctx) {
			if target, handled, err := connectUnboundSetupTarget(ctx, pinKey, addr); handled {
				return target, err
			}
		}
		conn, brokerHit := (*grpcclient.AgentConnection)(nil), false
		// dialled is the endpoint conn actually reached: addr, unless the
		// USB-direct fallback substituted another connection ("" then).
		dialled := addr
		if !cfg.disableSessionBroker {
			conn, brokerHit = connectPinnedSessionKeyed(ctx, addr, pinKey)
		}
		if brokerHit {
			rt("  ↳ reusable session connection")
			// A broker hit passed a live health probe: it is a proof-of-life
			// exit like connectAgentAtAddressWithProvisionedHint's, and must
			// refresh the discovery/LKG entry the same way — otherwise a
			// device reached exclusively through its broker ages out of the
			// cache while being connected to continuously.
			cliDial.CacheConnectSuccess(addr, conn)
		} else {
			provisionedMTLS := deferProvisionedMTLSCheck(ctx, addr)
			var err error
			conn, err = connectResolvedAgentKeyed(ctx, device, addr, pinKey, provisionedMTLS)
			rt("  ↳ connectResolvedAgent (dial+probe)")
			if err != nil {
				if errors.Is(err, ErrUserCancelled) {
					return nil, err
				}
				// Enrollment offers to trust this same device itself; return
				// before the recovery prompts below.
				if cfg.enrollmentTrustRecovery && errors.Is(err, agentdial.ErrNoAuthenticatedEndpoint) {
					return nil, err
				}
				if !cfg.readOnlyMonitoring {
					conn, err = recoverAgentConnection(ctx, recoveryDeviceName(device, addr), cfg.nonInteractive, err, func() (*grpcclient.AgentConnection, error) {
						return connectResolvedAgentKeyed(ctx, device, addr, pinKey, provisionedMTLS)
					})
				}
				if err == nil {
					// Continue with the same target's pin and version checks below.
				} else if ctx.Err() != nil || cfg.readOnlyMonitoring || stopConnectionRecovery(err) || errors.Is(err, agentdial.ErrProvisionedAgentUnauthorized) ||
					(cfg.enrollmentTrustRecovery && errors.Is(err, agentdial.ErrNoAuthenticatedEndpoint)) {
					return nil, err
				} else if usbConn, ok := usbDirectFallback(ctx, pinKey); ok {
					// The same fallback connectToAgentDirect makes, at the same
					// point: addr is unreachable but the same device (verified by
					// hostname) is on USB — use it directly. It is not the address
					// that was asked for, so it is never treated as the typed one.
					//
					// It is still the device that was asked for, and the check
					// below judges it under pinKey (see keepAsRequestedDevice).
					keepAsRequestedDevice(usbConn, pinKey)
					conn, dialled = usbConn, ""
				} else {
					return nil, err
				}
			}
		}
		// Judged under the key it was dialled with — unless a local VM started
		// or stopped meanwhile, which refuses it with nothing recorded or
		// marked. The typed address goes with it, for a running VM's bare-key
		// record (see typedVMBarePinKey). A connection the USB fallback
		// substituted is judged under the same key, the requested device's,
		// and was never dialled at the typed address.
		if keyErr := cliDial.RecheckDialPinKey(addr, pinKey); keyErr != nil {
			conn.Close()
			return nil, keyErr
		}
		if pinErr := enforceDevicePinAt(pinKey, dialled, conn); pinErr != nil {
			conn.Close()
			return nil, pinErr
		}
		markTypedVMConnection(conn, pinKey, dialled)
		if !cfg.suppressUpdateCheck {
			var updateErr error
			conn, updateErr = checkAndOfferUpdateFn(ctx, conn)
			if updateErr != nil {
				return nil, updateErr
			}
		}
		rt("  ↳ checkAndOfferUpdate")
		if !brokerHit && !cfg.disableSessionBroker {
			startPinnedSession(addr, conn)
		}
		return &SelectedDevice{Agent: conn}, nil
	}

	// No device specified — run the picker unless prompts are disabled.
	if jsonOutput || (cfg.nonInteractive && monitoringPickerTimeout(ctx) == 0) {
		return nil, commandErrorf(errNoDevice, "%s", noDeviceMessage)
	}

	picked, pickErr := pickTargetDeviceFn(ctx, cfg.excludeProviderKeys, cfg.includeBluetooth, cfg.suppressUpdateCheck, cfg.disablePickerEnroll)
	if pickErr != nil {
		return nil, pickErr
	}
	if pinErr := enforceSelectedDevicePin(picked); pinErr != nil {
		return nil, pinErr
	}
	return picked, nil
}

// explicitProviderProbeTimeout bounds a runtime probe when the user named the
// runtime (--device docker): longer than a discovery sweep's, because here a
// slow-but-healthy daemon (busy with a build, just resumed) is worth waiting
// for rather than reporting "no devices found".
const explicitProviderProbeTimeout = 10 * time.Second

// explicitProviderDevice selects the first device of p, the provider the user
// named with --device. A runtime that doesn't answer within
// explicitProviderProbeTimeout may be starting; with a person at the
// terminal it gets as long as ensureDockerDaemon's wait (dockerDaemonReadyWait)
// before it is reported, as device_unreachable: the named target didn't answer.
func explicitProviderDevice(ctx context.Context, p providers.DeviceProvider) (*SelectedDevice, error) {
	devices, err := p.DiscoverDevices(providers.WithProbeTimeout(ctx, explicitProviderProbeTimeout))
	var slow *providers.ProbeTimeoutError
	if errors.As(err, &slow) && humanPresent() {
		fmt.Fprintf(terminaloutput.Stderr, "%s is not responding yet; waiting up to %s for it...\n", p.DisplayName(), dockerDaemonReadyWait)
		devices, err = p.DiscoverDevices(providers.WithProbeTimeout(ctx, dockerDaemonReadyWait))
	}
	if err != nil {
		if errors.As(err, &slow) {
			return nil, commandErrorf(errDeviceUnreachable, "%w — check that %s is running and responsive, then try again", err, p.DisplayName())
		}
		return nil, fmt.Errorf("discovering %s devices: %w", p.DisplayName(), err)
	}
	if len(devices) == 0 {
		return nil, commandErrorf(errNoDevice, "no %s devices found", p.DisplayName())
	}
	return &SelectedDevice{
		External: &devices[0],
		Provider: p,
	}, nil
}

var findDeviceByIDFn = findDeviceByID

// findDeviceByID searches all available providers for a device whose ID
// matches the given string (e.g. "adb:emulator-5554").
func findDeviceByID(ctx context.Context, id string) *SelectedDevice {
	if device, matched := providers.FindSelectedLiteUSB(ctx, id); matched {
		if device == nil {
			return nil
		}
		return &SelectedDevice{External: device, Provider: &providers.MicroWendyProvider{}}
	}
	for _, p := range providers.AvailableProviders() {
		devices, err := p.DiscoverDevices(ctx)
		if err != nil {
			continue
		}
		for _, d := range devices {
			if d.ID == id {
				d := d // copy for stable pointer
				return &SelectedDevice{
					External: &d,
					Provider: p,
				}
			}
		}
	}
	return nil
}

// ensureAppConfig loads wendy.json from cfgPath. If the file does not exist
// and stdin is a TTY (or autoAccept is true), a default config is created automatically.
func ensureAppConfig(cfgPath string, autoAccept bool) (*appconfig.AppConfig, error) {
	cfg, err := appconfig.LoadFromFile(cfgPath)
	if err == nil {
		return cfg, nil
	}

	// If the error is anything other than "file not found", return it as-is
	// (e.g. a JSON parse error).
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	dir := filepath.Dir(cfgPath)
	dirName := appIDFromName(filepath.Base(dir))

	if !autoAccept {
		// File doesn't exist. If we're not in an interactive terminal, give a
		// helpful error message.
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return nil, fmt.Errorf("wendy.json not found; run 'wendy init <app-id>' to create one")
		}

		cliLogln("No wendy.json found in current directory.")
		if !confirmFn(fmt.Sprintf("Create one with app ID %q?", dirName)) {
			return nil, fmt.Errorf("wendy.json is required; run 'wendy init <app-id>' to create one")
		}
	}

	// Detect language from the project files on disk.
	language := ""
	platform := ""
	projectType, _ := projectinput.DetectType(dir) // ignore multiple-xcodeproj error for config init
	switch projectType {
	case "python":
		language = "python"
	case "swift":
		language = "swift"
	case "xcode":
		language = "swift"
	case "esp-idf":
		platform = appconfig.PlatformWendyLite
	}

	entitlements := defaultEntitlements(projectType, "")

	newCfg := &appconfig.AppConfig{
		AppID:        dirName,
		Version:      "0.1.0",
		Platform:     platform,
		Language:     language,
		Entitlements: entitlements,
	}

	data, marshalErr := json.MarshalIndent(newCfg, "", "  ")
	if marshalErr != nil {
		return nil, fmt.Errorf("marshaling config: %w", marshalErr)
	}

	if writeErr := os.WriteFile(cfgPath, data, 0o644); writeErr != nil {
		return nil, fmt.Errorf("writing wendy.json: %w", writeErr)
	}

	cliLogln("Created wendy.json for %s", dirName)
	return newCfg, nil
}

// pickerEntry is the value stored in each PickerItem.
type pickerEntry struct {
	mergedDevice   *models.DiscoveredDevice
	externalDevice *models.ExternalDevice
	provider       providers.DeviceProvider
}

// mergePickerItem merges a newly discovered transport into an existing picker
// item for the same physical device. It combines connection types, prefers
// LAN addresses, and merges the underlying DiscoveredDevice fields.
// nextProbeState resolves the probe state for a merged picker row. A succeeded
// probe (ProbeOK) is sticky: it survives a later transient failure and is never
// reset to the spinner when the device is rediscovered. A failed probe stays
// failed until a retry succeeds, and is not flipped back to the spinner on
// rediscovery. ProbeNone (non-LAN transports) never overrides a real state.
func nextProbeState(existing, incoming tui.ProbeState) tui.ProbeState {
	switch incoming {
	case tui.ProbeOK:
		return tui.ProbeOK
	case tui.ProbeFailed:
		if existing == tui.ProbeOK {
			return tui.ProbeOK
		}
		return tui.ProbeFailed
	case tui.ProbePending:
		if existing == tui.ProbeNone {
			return tui.ProbePending
		}
		return existing
	default:
		return existing
	}
}

func mergePickerItem(existing *tui.PickerItem, incoming tui.PickerItem) {
	e, eOK := existing.Value.(*pickerEntry)
	n, nOK := incoming.Value.(*pickerEntry)
	if !eOK || !nOK || e.mergedDevice == nil || n.mergedDevice == nil {
		return
	}

	md := e.mergedDevice
	nd := n.mergedDevice
	// A physical row can precede the probe that learns its enrolled identity.
	// Retain that identity on the picker row too, so later mesh observations
	// join the existing path rather than adding another selectable device.
	if existing.IdentityKey == "" {
		existing.IdentityKey = incoming.IdentityKey
	}
	if nd.Mesh != nil {
		md.Mesh = nd.Mesh
	}
	if md.PrincipalURI == "" {
		md.PrincipalURI = nd.PrincipalURI
		md.TenantUUID = nd.TenantUUID
	}

	if nd.LAN != nil && md.LAN == nil {
		md.LAN = nd.LAN
		existing.Address = incoming.Address
		// A LAN entry carries the friendly displayname TXT record; prefer it over
		// a BLE-advertised hostname for both the visible name and the sort order.
		if incoming.Name != "" {
			existing.Name = incoming.Name
			md.DisplayName = nd.DisplayName
			existing.SortKey = deviceSortKey(existing.Name, existing.USB)
		}
	} else if nd.LAN != nil && lanRowAddressRank(incoming.Address) > lanRowAddressRank(existing.Address) {
		// A later sighting changes the address the row shows only for a
		// better-ranked one, so the result does not depend on which sighting
		// arrived first. The row's device record, and so what is dialled, stays.
		existing.Address = incoming.Address
	}
	if nd.LAN != nil && md.LAN != nil && nd.LAN.ID == md.LAN.ID {
		// A later event from the same device carries its current cable record.
		md.LAN.WiredAddresses = nd.LAN.WiredAddresses
	}
	if nd.LAN != nil && md.LAN != nil && nd.LAN.USB != "" && md.LAN.USB == "" {
		md.LAN.USB = nd.LAN.USB
		md.LAN.NetworkInterface = nd.LAN.NetworkInterface
	}
	if nd.LAN != nil && nd.LAN.USB != "" && existing.USB == "" {
		existing.USB = nd.LAN.USB
		existing.SortKey = deviceSortKey(existing.Name, nd.LAN.USB)
	}
	if nd.Bluetooth != nil && md.Bluetooth == nil {
		md.Bluetooth = nd.Bluetooth
	}
	for _, ext := range nd.Externals {
		found := false
		for _, e := range md.Externals {
			if e.ID == ext.ID {
				found = true
				break
			}
		}
		if !found {
			md.Externals = append(md.Externals, ext)
			sort.Slice(md.Externals, func(i, j int) bool {
				return md.Externals[i].Rank() > md.Externals[j].Rank()
			})
		}
	}
	if md.LAN == nil && len(nd.Externals) > 0 && existing.Address == "" {
		existing.Address = incoming.Address
	}

	if md.AgentVersion == "" {
		md.AgentVersion = nd.AgentVersion
		existing.AgentVersion = incoming.AgentVersion
	}
	if md.OS == "" {
		md.OS = nd.OS
	}
	if md.OSVersion == "" {
		md.OSVersion = nd.OSVersion
		existing.OSVersion = incoming.OSVersion
	}
	if md.CPUArchitecture == "" {
		md.CPUArchitecture = nd.CPUArchitecture
	}

	if existing.AgentVersion == "" {
		existing.AgentVersion = incoming.AgentVersion
	}
	if existing.OSVersion == "" {
		existing.OSVersion = incoming.OSVersion
	}

	if existing.Name == "" {
		existing.Name = incoming.Name
	}

	// Rebuild the type string from the merged transports.
	existing.Type = md.ConnectionTypes()
	existing.OS = md.DisplayOS()

	// Propagate security status: LAN probes determine mTLS, BLE doesn't. Once
	// we know a device is insecure (or secure), update the existing item.
	// The same goes for the provisioned state and the probe-failure hint, which
	// clears once a probe succeeds.
	if nd.LAN != nil {
		existing.Insecure = incoming.Insecure
		existing.Provisioned = incoming.Provisioned
		existing.Hint = incoming.Hint
	}
	// A Wendy Lite row has no LAN probe to speak for it: each of its transports
	// reports its own mTLS state, and pickerSelection connects over the
	// highest-ranked one (Externals[0], kept sorted above). Recompute from that
	// transport so the warning describes the connection we would actually make,
	// whichever order the transports were discovered in.
	if md.LAN == nil && len(md.Externals) > 0 {
		existing.Insecure = liteExternalInsecure(md.Externals[0])
	}

	existing.Probe = nextProbeState(existing.Probe, incoming.Probe)
}

// deviceSortKey orders device rows by display name, floating USB-tethered
// devices ("0_") above everything else ("1_"). It sorts on the human-facing
// name rather than the dedup key so rows stay ordered by name even though
// deduplication now keys on the hostname (see deviceDedupKey).
func deviceSortKey(name, usb string) string {
	prefix := "1_"
	if usb != "" {
		prefix = "0_"
	}
	return prefix + strings.ToLower(name)
}

// deviceDedupKey returns the cross-transport dedup key for a picker row: the
// device's normalized hostname when known, so an mDNS entry (friendly
// displayname) and a BLE entry (raw hostname) for the same physical device
// collapse into a single row. Falls back to the display name when no hostname
// is available.
func deviceDedupKey(hostKey, displayName string) string {
	if hostKey != "" {
		return hostKey
	}
	return strings.ToLower(displayName)
}

// hideLocalProviders returns a copy of excludes that additionally hides the
// local run targets (this machine, Docker/OrbStack, Apple Container) unless the
// user opts them back in via providers.ShowLocalDevices. The input map is left
// untouched (and may be nil); the picker lists separate WendyOS devices by
// default so local runtimes don't crowd out real hardware.
func hideLocalProviders(excludes map[string]bool) map[string]bool {
	merged := make(map[string]bool, len(excludes)+len(providers.LocalProviderKeys()))
	for k, v := range excludes {
		merged[k] = v
	}
	if !providers.ShowLocalDevices() {
		for _, k := range providers.LocalProviderKeys() {
			merged[k] = true
		}
	}
	return merged
}

// liteExternalInsecure reports whether a Wendy Lite transport will run without
// mTLS. The Lite firmware advertises mtls=false until it is enrolled (see the
// wendy-com doc), and connectClient dials such a device with ConnectInsecure (or ConnectViaBLEInsecure for BLE) —
// so the row deserves the same warning a plaintext WendyOS device gets. Only an
// explicit "false" counts: a serial row carries no mtls key at all, and an
// absent key is not evidence of an unsecured connection.
func liteExternalInsecure(dev *models.ExternalDevice) bool {
	return dev != nil && dev.ConnectionInfo["mtls"] == "false"
}

// unflashedLiteDedupKey keys a board with no Wendy Lite firmware by its port
// rather than its synthetic display name, so the row it gets once it identifies
// itself can supersede it.
func unflashedLiteDedupKey(serialPort string) string {
	return "wendy-lite-unflashed:" + serialPort
}

// externalProviderPickerItem builds the picker row for a device discovered
// through an external provider. wendy-lite devices are presented as merged
// devices (like LAN discoveries) so they share the LAN row layout.
func externalProviderPickerItem(prov providers.DeviceProvider, dev *models.ExternalDevice) tui.PickerItem {
	if prov.Key() == "wendy-lite" {
		item := tui.PickerItem{
			IdentityKey:  models.CanonicalDevicePrincipal("spiffe://wendy.sh/tenant/" + dev.ConnectionInfo["tenantId"] + "/device/" + dev.LiteDedupID()),
			Name:         dev.DisplayName,
			DedupKey:     dev.LiteDedupID(),
			Type:         dev.ConnectionType(),
			Address:      dev.ConnectionInfo["ip"],
			Insecure:     liteExternalInsecure(dev),
			AgentVersion: dev.AgentVersion,
			OS:           "Wendy Lite",
			OSVersion:    dev.OSVersion,
			Value: &pickerEntry{mergedDevice: &models.DiscoveredDevice{
				DisplayName:     dev.DisplayName,
				AgentVersion:    dev.AgentVersion,
				OSVersion:       dev.OSVersion,
				CPUArchitecture: dev.CPUArchitecture,
				Externals:       []*models.ExternalDevice{dev},
			}},
		}
		if port := dev.ConnectionInfo["serialPort"]; port != "" {
			// A busy port has no identity either; key it the same way so the
			// row is replaced once the board can be opened and identifies itself.
			if dev.ConnectionInfo["needsInstall"] == "true" || dev.ConnectionInfo["busy"] == "true" {
				item.DedupKey = unflashedLiteDedupKey(port)
				// The branch sets no SortKey, so ordering falls back to the
				// dedup key; pin it to the name to keep the row's position.
				item.SortKey = strings.ToLower(dev.DisplayName)
			} else {
				item.Supersedes = unflashedLiteDedupKey(port)
			}
		}
		return item
	}
	return tui.PickerItem{
		Name:         dev.DisplayName,
		Type:         prov.DisplayName(),
		Address:      externalProviderAddress(dev.ProviderKey, dev.ID),
		AgentVersion: dev.AgentVersion,
		OS:           dev.OS,
		OSVersion:    dev.OSVersion,
		DedupKey:     dev.DisplayName,
		SortKey:      externalProviderSortKey(prov.Key(), dev.DisplayName),
		Hint:         externalProviderPickerHint(prov.Key()),
		Value:        &pickerEntry{externalDevice: dev, provider: prov},
	}
}

// providerPollDelay returns how long to wait before the next DiscoverDevices
// poll given how long the previous scan took: the remainder of the 3s cycle,
// but never less than 500ms between scans.
func providerPollDelay(elapsed time.Duration) time.Duration {
	delay := 3*time.Second - elapsed
	if delay < 500*time.Millisecond {
		delay = 500 * time.Millisecond
	}
	return delay
}

// discoverProviderForPicker feeds picker items for prov until ctx is done.
// Providers implementing providers.ContinuousDiscoverer are consumed as a
// stream; otherwise DiscoverDevices is polled on a 3-second cadence measured
// from the start of each scan (with a 500ms minimum gap, so slow scans don't
// stretch the period). If the stream fails to start or closes while the
// picker is still open, discovery falls back to polling.
//
// Both paths deliver a whole set of devices per send, and both are additive
// only: the picker merges them with tui.PickerAddMsg, so a device that drops
// out of a later snapshot stays on screen. Removal would need PickerSetMsg,
// which replaces the picker's entire list — and one of these runs per
// provider into a shared picker, so each would clobber the others' rows.
//
// discoverModel (the `wendy discover` TUI) applies the same stream-else-poll
// choice, but its own way and with one deliberate difference: it does not fall
// back to polling when a stream closes, because DiscoverDevices cannot see BLE
// (see waitExternalSnapshot). The two are not shared code — this owns a
// goroutine and a send callback where that is a bubbletea message loop, and
// they scan different provider sets (AvailableProviders here so the picker only
// offers targets that can build, AllProviders there so discovery reports
// hardware regardless of toolchain) with different cadences and, as above,
// different accumulation semantics.
func discoverProviderForPicker(ctx context.Context, prov providers.DeviceProvider, send func([]tui.PickerItem)) {
	if cd, ok := prov.(providers.ContinuousDiscoverer); ok {
		if ch, err := cd.DiscoverDevicesContinuous(ctx); err == nil {
			for devices := range ch {
				items := make([]tui.PickerItem, 0, len(devices))
				for i := range devices {
					items = append(items, externalProviderPickerItem(prov, &devices[i]))
				}
				if len(items) > 0 {
					send(items)
				}
			}
			if ctx.Err() != nil {
				return
			}
		}
	}

	for {
		start := time.Now()
		devices, err := prov.DiscoverDevices(ctx)
		if err == nil {
			var items []tui.PickerItem
			for i := range devices {
				items = append(items, externalProviderPickerItem(prov, &devices[i]))
			}
			if len(items) > 0 {
				send(items)
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(providerPollDelay(time.Since(start))):
		}
	}
}

// The monitoring picker starts the connection deadline after selection and
// skips automatic connection recovery.
type monitoringPickerTimeoutKey struct{}

func monitoringPickerTimeout(ctx context.Context) time.Duration {
	timeout, _ := ctx.Value(monitoringPickerTimeoutKey{}).(time.Duration)
	return timeout
}

// pickDevice runs the interactive Local | Cloud TUI. The local page discovers
// devices across all transports and providers; the cloud page lists the
// selected organization's online Wendy Cloud devices.
// LAN discovery runs continuously so devices that come online after the
// initial scan still appear in the picker.
// excludeProviders hides the named provider keys from the picker. Local run
// targets are hidden on top of these unless providers.ShowLocalDevices is set.
// includeBluetooth enables the BLE scan; it is off by default so commands that
// cannot talk over BLE never show a device they can't use (see
// IncludeBluetooth).
func pickDevice(ctx context.Context, excludeProviders map[string]bool, includeBluetooth bool, suppressUpdateCheck bool, disableEnroll bool) (*SelectedDevice, error) {
	cfg, err := config.Load()
	if err != nil {
		cfg = nil
	}
	cloudAuth := devicePickerInitialAuth(cfg)
	openOn := devicePickerLocalTab

	for {
		selected, err := pickDeviceWithCloudAuth(ctx, excludeProviders, includeBluetooth, suppressUpdateCheck, cloudAuth, disableEnroll, openOn)
		var enroll *errDevicePickerEnroll
		switch {
		case errors.As(err, &enroll):
			openOn = devicePickerLocalTab
			if err := enrollLocalPickerDevice(ctx, enroll.item, cloudAuth, suppressUpdateCheck); err != nil && !errors.Is(err, ErrUserCancelled) {
				return nil, err
			}
		case errors.Is(err, errDevicePickerLogin):
			openOn = devicePickerCloudTab
			if err := relogin(ctx, cloudAuth); err != nil {
				return nil, err
			}
			cfg, err = config.Load()
			if err != nil {
				return nil, fmt.Errorf("loading config after login: %w", err)
			}
			cloudAuth = devicePickerInitialAuth(cfg)
		case errors.Is(err, errDevicePickerSwitchOrg):
			openOn = devicePickerCloudTab
			cfg, err = config.Load()
			if err != nil {
				return nil, fmt.Errorf("loading config: %w", err)
			}
			picked, _, pickErr := switchCloudOrganization(ctx, cfg)
			if errors.Is(pickErr, ErrUserCancelled) {
				continue
			}
			if pickErr != nil {
				return nil, pickErr
			}
			cloudAuth = picked
		default:
			return selected, err
		}
	}
}

var (
	errDevicePickerLogin     = errors.New("device picker requested cloud login")
	errDevicePickerSwitchOrg = errors.New("device picker requested organization switch")
)

// errDevicePickerEnroll hands the highlighted row back without selecting it
// for the command that opened the picker. After enrollment, Enter is still
// required to choose a device for that command.
type errDevicePickerEnroll struct {
	item *tui.PickerItem
}

func (e *errDevicePickerEnroll) Error() string { return "device picker requested enrollment" }

func pickDeviceWithCloudAuth(ctx context.Context, excludeProviders map[string]bool, includeBluetooth bool, suppressUpdateCheck bool, cloudAuth *config.AuthConfig, disableEnroll bool, openOn devicePickerTab) (*SelectedDevice, error) {
	excludeProviders = hideLocalProviders(excludeProviders)

	picker := tui.NewPicker()
	picker.MergeItem = mergePickerItem

	defaultOrgID := int32(0)
	if loadedCfg, err := config.Load(); err == nil {
		defaultOrgID = defaultOrgForCloudAuth(loadedCfg, cloudAuth)
	}

	// Cancel continuous discovery when the picker exits.
	discoverCtx, discoverCancel := context.WithCancel(ctx)
	p := tea.NewProgram(newDevicePickerModel(discoverCtx, picker, cloudAuth, defaultOrgID, disableEnroll, openOn), tea.WithFilter(tui.InterruptFilter))

	sendLANItem := func(dev models.LANDevice, insecure bool, probe tui.ProbeState) {
		p.Send(devicePickerLocalMsg{msg: tui.PickerAddMsg{Items: []tui.PickerItem{lanPickerItem(dev, insecure, probe)}}})
	}
	// Probe cached addresses in the background and list only live discoveries.
	// The engine handles offline detection and retry (see discovery.StreamLAN).
	events := lanStreamFn(discoverCtx, cliLANStreamOptions(discoverCtx))
	go func() {
		// Picker rows dedup by hostname (deviceDedupKey/HostKey), so a
		// superseded connect-minted row and the TXT-id row that replaces it are
		// already the same row. lanPickerRows takes back the row a device
		// leaves behind when it comes back under another hostname.
		rows := newLANPickerRows()
		for ev := range events {
			for _, msg := range rows.eventMsgs(ev) {
				p.Send(devicePickerLocalMsg{msg: msg})
			}
		}
	}()

	go func() {
		ch, err := meshDirectoryWatch(discoverCtx)
		if err != nil {
			return
		}
		for snapshot := range ch {
			p.Send(devicePickerMeshMsg{snapshot})
		}
		p.Send(devicePickerMeshMsg{sessionbroker.OperatorDirectory{Version: 1, State: "unavailable"}})
	}()

	// USB well-known-address probe: a USB-attached device appears in the picker
	// even when mDNS is broken on this host — precisely the case the stream
	// above cannot cover, since it only ever learns of devices that announce
	// themselves. The picker's MergeItem dedupes the row against the mDNS entry
	// for the same device.
	go func() {
		// probeUSBDirectDevices returns only candidates whose agent already
		// answered GetAgentVersion, so these rows arrive fully resolved: no
		// pending spinner, no re-probe, and IsMTLS is the connection it made.
		for _, dev := range probeUSBDirectDevices(discoverCtx) {
			if discoverCtx.Err() != nil {
				return
			}
			sendLANItem(dev, !dev.IsMTLS, tui.ProbeOK)
		}
	}()

	// Continuous provider discovery — streamed when the provider supports it,
	// otherwise re-scanned on a 3-second cadence.
	for _, prov := range providers.AvailableProviders() {
		if excludeProviders[prov.Key()] {
			continue
		}
		go discoverProviderForPicker(discoverCtx, prov, func(items []tui.PickerItem) {
			p.Send(devicePickerLocalMsg{msg: tui.PickerAddMsg{Items: items}})
		})
	}

	// Continuous Bluetooth discovery — re-scan every 5 seconds.
	if includeBluetooth {
		go func() {
			for {
				bleDevices, err := discovery.DiscoverBluetooth(discoverCtx, true)
				if err == nil && len(bleDevices) > 0 {
					var items []tui.PickerItem
					for i := range bleDevices {
						os := bleDevices[i].OS
						if !bleDevices[i].IsWendyAgent() {
							os = "Wendy Lite"
						}
						items = append(items, tui.PickerItem{
							Name:     bleDevices[i].DisplayName,
							DedupKey: deviceDedupKey(bleDevices[i].HostKey(), bleDevices[i].DisplayName),
							SortKey:  deviceSortKey(bleDevices[i].DisplayName, ""),
							Type:     "BLE",
							Address:  bleDevices[i].Address,
							// A Lite device reports firmware here, not an agent version.
							AgentVersion:  bleDevices[i].AgentVersion,
							AgentOutdated: bleDevices[i].IsWendyAgent() && agentBehindCLI(version.Version, bleDevices[i].AgentVersion),
							OS:            os,
							OSVersion:     bleDevices[i].OSVersion,
							Value: &pickerEntry{mergedDevice: &models.DiscoveredDevice{
								DisplayName:     bleDevices[i].DisplayName,
								AgentVersion:    bleDevices[i].AgentVersion,
								OS:              bleDevices[i].OS,
								OSVersion:       bleDevices[i].OSVersion,
								CPUArchitecture: bleDevices[i].CPUArchitecture,
								Bluetooth:       &bleDevices[i],
							}},
						})
					}
					p.Send(devicePickerLocalMsg{msg: tui.PickerAddMsg{Items: items}})
				}

				select {
				case <-discoverCtx.Done():
					return
				case <-time.After(5 * time.Second):
				}
			}
		}()
	}

	finalModel, err := tui.RunProgram(p)
	discoverCancel() // stop all background discovery
	if err != nil {
		return nil, fmt.Errorf("device picker: %w", err)
	}

	dm, ok := finalModel.(devicePickerModel)
	if !ok {
		return nil, fmt.Errorf("device picker returned unexpected model %T", finalModel)
	}
	switch dm.action {
	case devicePickerLogin:
		return nil, errDevicePickerLogin
	case devicePickerSwitchOrg:
		return nil, errDevicePickerSwitchOrg
	case devicePickerEnroll:
		return nil, dm.enroll
	}
	if dm.cancelled {
		return nil, ErrUserCancelled
	}
	choice, ok := dm.choice()
	if !ok {
		return nil, commandErrorf(errNoDevice, "no device selected")
	}
	if timeout := monitoringPickerTimeout(ctx); timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	switch choice.Tab {
	case devicePickerCloudTab:
		if choice.CloudV2 != nil {
			selector, err := cloudDiscoverySelector(cloudAuth, cloudDiscoveryDevice{v2: choice.CloudV2})
			if err != nil {
				return nil, err
			}
			if isLiteCloudAsset(choice.CloudV2) {
				cliLogln("Connecting to %s via Wendy Cloud relay...", choice.CloudV2.GetName())
				return cloudLiteSelectedDevice(cloudAuth, choice.CloudV2, selector)
			}
			conn, err := connectCloudAssetV2(ctx, cloudAuth, choice.CloudV2, dm.cloud.brokerURL)
			if err != nil {
				return nil, err
			}
			return &SelectedDevice{Agent: conn, Selector: selector}, nil
		}
		selector, err := cloudAssetSelector(cloudAuth, choice.Cloud)
		if err != nil {
			return nil, err
		}
		conn, err := connectCloudAsset(ctx, cloudAuth, choice.Cloud, dm.cloud.brokerURL)
		if err != nil {
			return nil, err
		}
		return &SelectedDevice{Agent: conn, Selector: selector}, nil
	case devicePickerSimulatorTab:
		return connectSimulatorChoiceFn(ctx, choice.Simulator, suppressUpdateCheck)
	default:
		return connectLocalPickerChoice(ctx, choice.Local, suppressUpdateCheck)
	}
}

// lanPickerEventMsg keeps unverified cache entries out of the device picker.
// A later live confirmation can add the device even after a failed probe.
func lanPickerEventMsg(ev discovery.LANEvent) tea.Msg {
	switch ev.Kind {
	case discovery.LANCached, discovery.LANOffline:
		return nil
	case discovery.LANRetracted:
		if models.CanonicalDevicePrincipal(ev.Device.PrincipalURI) != "" {
			return tui.PickerMapMsg{Map: func(item tui.PickerItem) (tui.PickerItem, bool) { return withoutLANPickerItem(item, ev.Device) }}
		}
		return lanPickerRemoveMsg(ev.Device)
	default:
		probe, insecure := lanRowState(ev)
		return tui.PickerAddMsg{Items: []tui.PickerItem{lanPickerItem(ev.Device, insecure, probe)}}
	}
}

// lanPickerRows turns the discovery stream's events into picker messages and
// keeps one LAN row per device the stream reports.
//
// The stream identifies a device by its cache identity (the TXT device id);
// the picker keys rows by hostname. A board that takes a new hostname, as one
// does when it applies the name chosen at install, therefore arrives as the
// same device under a new row key, and lanPickerEventMsg alone would add a
// second row and leave the first. Here the row a device was last listed under
// is remembered, and taken back when the stream reports that device under
// another hostname or names it as replaced (LANEvent.Supersedes).
//
// Those two are the only grounds for removing a row: the stream saying this is
// the same device. A name or an address alone is never one.
type lanPickerRows struct {
	listed map[string]models.LANDevice // cache identity -> device as last listed
}

func newLANPickerRows() *lanPickerRows {
	return &lanPickerRows{listed: make(map[string]models.LANDevice)}
}

// eventMsgs returns the picker messages for one stream event, in the order
// they must be delivered.
func (r *lanPickerRows) eventMsgs(ev discovery.LANEvent) []tea.Msg {
	msg := lanPickerEventMsg(ev)
	if msg == nil {
		return nil
	}
	identity := discoverycache.Key(ev.Device.ID, ev.Device.DisplayName)
	add, listing := msg.(tui.PickerAddMsg)
	if !listing {
		delete(r.listed, identity) // retracted: lanPickerEventMsg drops its row
		return []tea.Msg{msg}
	}

	rowKey := lanPickerRemoveMsg(ev.Device).Key
	var msgs []tea.Msg
	for _, earlier := range []string{identity, ev.Supersedes} {
		previous, known := r.listed[earlier]
		if !known {
			continue
		}
		delete(r.listed, earlier)
		staleKey := lanPickerRemoveMsg(previous).Key
		if strings.EqualFold(staleKey, rowKey) || r.rowListed(staleKey) {
			// Still this device's row, or one another device is listed under.
			continue
		}
		switch {
		case models.CanonicalDevicePrincipal(previous.PrincipalURI) != "":
			// As for a retraction: take only the LAN path, so a mesh path
			// merged into the row survives.
			msgs = append(msgs, lanPickerEventMsg(discovery.LANEvent{Kind: discovery.LANRetracted, Device: previous}))
		case add.Items[0].Supersedes == "":
			// The picker swaps the rows in one step and keeps the highlight
			// on the replacement.
			add.Items[0].Supersedes = staleKey
		default:
			msgs = append(msgs, tui.PickerRemoveMsg{Key: staleKey})
		}
	}
	r.listed[identity] = ev.Device
	return append(msgs, add)
}

// rowListed reports whether any device is currently listed under rowKey.
func (r *lanPickerRows) rowListed(rowKey string) bool {
	for _, dev := range r.listed {
		if strings.EqualFold(lanPickerRemoveMsg(dev).Key, rowKey) {
			return true
		}
	}
	return false
}

// lanRowAddressRank is the one rule for which address a LAN row shows. The
// fixed USB address (discovery.WellKnownUSBAddr, which a WendyOS board adds to
// its USB gadget interface next to that interface's own link-local address)
// outranks every other address. Which of the two a lookup returns first is
// arbitrary, so without a rank two USB boards could show one kind each. All
// other addresses rank equal, so a row keeps the one it showed first.
func lanRowAddressRank(address string) int {
	if address == "" {
		return 0
	}
	host := address
	if h, _, err := net.SplitHostPort(address); err == nil {
		host = h
	}
	if ip, err := netip.ParseAddr(host); err == nil && ip.Zone() != "" && ip.WithZone("") == netip.MustParseAddr(discovery.WellKnownUSBAddr) {
		return 2
	}
	return 1
}

// lanRowAddress is the address a LAN row shows for dev: the first address the
// CLI dials, unless a better-ranked one (see lanRowAddressRank) is among those
// the device was heard at. It is display only. What is dialled, and in which
// order, still comes from lanAgentAddresses and lanDialCandidates.
func lanRowAddress(dev models.LANDevice) string {
	best := preferredLANAddress(dev)
	if dev.Mesh {
		return best
	}
	for _, heard := range dev.Addresses {
		if candidate := agentdial.HostPort(heard, lanAgentPort(dev)); lanRowAddressRank(candidate) > lanRowAddressRank(best) {
			best = candidate
		}
	}
	return best
}

// lanPickerItem is the run picker's row for a LAN device.
func lanPickerItem(dev models.LANDevice, insecure bool, probe tui.ProbeState) tui.PickerItem {
	devCopy := dev
	// While the probe is still in flight the Agent/OS columns show a
	// spinner, so suppress the probe-failure hint until we actually know the
	// probe failed.
	hint := ""
	if probe != tui.ProbePending {
		hint = lanProbeHint(&devCopy)
	}
	kind := "LAN"
	if dev.Mesh {
		kind = "Mesh"
	}
	os := dev.OS
	if dev.WendyLite {
		os = "Wendy Lite"
	}
	return tui.PickerItem{
		IdentityKey:   models.CanonicalDevicePrincipal(dev.PrincipalURI),
		Name:          dev.DisplayName,
		Type:          kind,
		USB:           dev.USB,
		Address:       lanRowAddress(dev),
		AgentVersion:  dev.AgentVersion,
		AgentOutdated: agentBehindCLI(version.Version, dev.AgentVersion),
		OS:            os,
		OSVersion:     dev.OSVersion,
		Provisioned:   lanProvisionedDisplay(&devCopy),
		Hint:          hint,
		Probe:         probe,
		DedupKey:      deviceDedupKey(dev.HostKey(), dev.DisplayName),
		SortKey:       deviceSortKey(dev.DisplayName, dev.USB),
		Insecure:      insecure,
		Value: &pickerEntry{mergedDevice: &models.DiscoveredDevice{
			DisplayName:     dev.DisplayName,
			AgentVersion:    dev.AgentVersion,
			OS:              dev.OS,
			OSVersion:       dev.OSVersion,
			CPUArchitecture: dev.CPUArchitecture,
			LAN:             &devCopy,
			PrincipalURI:    dev.PrincipalURI, TenantUUID: dev.TenantUUID,
		}},
	}
}

// lanPickerRemoveMsg takes back the row lanPickerItem built for dev, under the
// same key it was added with.
func lanPickerRemoveMsg(dev models.LANDevice) tui.PickerRemoveMsg {
	return tui.PickerRemoveMsg{Key: deviceDedupKey(dev.HostKey(), dev.DisplayName)}
}

// connectLocalPickerChoice turns a Local-tab selection into a connection. Lifted
// verbatim out of pickDeviceWithCloudAuth so the three-way dispatch above stays
// readable on one screen.
func connectLocalPickerChoice(ctx context.Context, sel *tui.PickerItem, suppressUpdateCheck bool) (*SelectedDevice, error) {
	if sel == nil {
		return nil, commandErrorf(errNoDevice, "no device selected")
	}

	entry, ok := sel.Value.(*pickerEntry)
	if !ok {
		return nil, fmt.Errorf("invalid picker selection")
	}

	// Merged LAN/Bluetooth/External device — prefer LAN (gRPC), fall back to BLE/External.
	if entry.mergedDevice != nil {
		d := entry.mergedDevice
		if d.Mesh != nil && d.LAN == nil && len(d.Externals) == 0 {
			picked, _, err := connectNamedDeviceSelector(ctx, d.Mesh.Selector, suppressUpdateCheck)
			return picked, err
		}
		if d.LAN != nil {
			// Wi-Fi setup keeps the ordinary address walk and Bluetooth
			// shortcut; its probes and the picked dial try the setup endpoint.
			if unboundSetupScopeFrom(ctx) == unboundSetupEnrollment {
				return connectPickedLANDevice(ctx, d, preferredLANAddress(*d.LAN), suppressUpdateCheck)
			}
			addr, _, _, _, err := resolveLANAgentVersion(ctx, *d.LAN)
			if err != nil {
				// LAN metadata lookups can fail on provisioned devices without CLI certs.
				// In that case, still try the preferred address once before falling back.
				addr = preferredLANAddress(*d.LAN)
			}
			if addr == "" {
				if d.Bluetooth != nil {
					return &SelectedDevice{Bluetooth: d.Bluetooth}, nil
				}
				if err != nil {
					return nil, err
				}
				return nil, fmt.Errorf("selected LAN device has no usable address")
			}
			return connectPickedLANDevice(ctx, d, addr, suppressUpdateCheck)
		}

		// Wendy Lite device — set both BLE and External+Provider when
		// available so callers can pick the right transport.
		sel := &SelectedDevice{}
		if d.Bluetooth != nil {
			sel.Bluetooth = d.Bluetooth
		}
		if len(d.Externals) > 0 {
			external := *d.Externals[0]
			if mesh := d.Mesh; mesh != nil && external.ProviderKey == "wendy-lite" && external.ConnectionType() == "USB" && external.ConnectionInfo["tenantId"] == mesh.Tenant && external.LiteDedupID() == mesh.Device {
				external.MeshSelector = mesh.Selector
			}
			sel.External = &external
			sel.Provider = providers.ProviderForKey(external.ProviderKey)
		}
		if sel.Bluetooth != nil || sel.External != nil {
			return sel, nil
		}
	}

	// External provider device.
	if entry.externalDevice != nil && entry.provider != nil {
		return &SelectedDevice{
			External: entry.externalDevice,
			Provider: entry.provider,
		}, nil
	}

	return nil, fmt.Errorf("selected device type is not yet supported")
}

// agentPlatformOS maps the OS an Agent reports to a platform OS. Linux Agents
// return /etc/os-release's distribution ID, while other builds return GOOS.
// Preserve known non-Linux platforms and normalize distro IDs.
func agentPlatformOS(name string) string { return agentplatform.OS(name) }

func registryPort(agentOS string) int {
	if agentOS == "darwin" {
		return 5555
	}
	return 5000
}

// platformOS extracts the OS component from a platform string like "linux/arm64".
func platformOS(platform string) string {
	if i := strings.IndexByte(platform, '/'); i >= 0 {
		return platform[:i]
	}
	return platform
}
