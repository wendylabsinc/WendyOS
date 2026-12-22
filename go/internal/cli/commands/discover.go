package commands

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	bubbleTable "github.com/charmbracelet/bubbles/table"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentupgrade"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/env"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/version"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func newDiscoverCmd() *cobra.Command {
	var discoverType string
	var timeout time.Duration

	cmd := &cobra.Command{
		Use:   "discover",
		Short: "Discover nearby, mesh, and Cloud Wendy devices",
		Long:  "Find WendyOS devices and Wendy Lite boards. Use --type usb to list USB-connected Lite boards and USB-connected WendyOS devices. A fresh scan identifies boards held by the mesh owner and shows a port reserved for flashing as busy. Use --timeout for a one-shot local scan, or Ctrl+C to leave continuous discovery.",
		RunE: func(cmd *cobra.Command, args []string) error {
			var opts discovery.DiscoveryOptions

			switch discoverType {
			case "usb":
				opts.Types = []models.InterfaceType{models.InterfaceUSB}
			case "lan":
				opts.Types = []models.InterfaceType{models.InterfaceLAN}
			case "bluetooth":
				opts.Types = []models.InterfaceType{models.InterfaceBluetooth}
			case "mesh":
				opts.Types = []models.InterfaceType{models.InterfaceMesh}
			case "external":
				opts.Types = []models.InterfaceType{models.InterfaceExternal}
			case "all", "":
				// discover all types
			default:
				return fmt.Errorf("unknown discovery type: %s (valid: usb, lan, bluetooth, external, mesh, all)", discoverType)
			}

			// Pre-flight: on Linux, if a Wendy USB device is tethered but its
			// host link isn't configured, offer to set it up so it shows up in
			// the scan below. No-op on other platforms / non-interactive runs.
			if discoverType != "mesh" {
				_ = maybeOfferUSBSetup(cmd.Context())
			}

			if err := prepareDiscoveryCertificate(cmd.Context(), opts); err != nil {
				return err
			}

			timeoutSet := cmd.Flags().Changed("timeout")

			// Only the JSON and one-shot paths read opts.LAN; the continuous
			// TUI streams LAN devices itself (startLANStream). Both want the
			// CLI's cache+probe collection, and building it here rather than
			// up front spares the TUI a second simulator filter, whose
			// learners would dial every booting VM twice.
			if jsonOutput {
				if !timeoutSet {
					timeout = 5 * time.Second
				}
				opts.Timeout = timeout
				opts.LAN = cliLANStreamOptions(cmd.Context())
				// JSON output always lists every target so scripts/MCP keep the
				// full set regardless of WENDY_SHOW_LOCAL_DEVICES.
				return discoverJSON(cmd.Context(), opts)
			}

			if timeoutSet {
				opts.Timeout = timeout
				opts.LAN = cliLANStreamOptions(cmd.Context())
				return discoverOnce(cmd.Context(), opts, providers.ShowLocalDevices())
			}
			return discoverContinuous(cmd.Context(), opts, providers.ShowLocalDevices())
		},
	}

	cmd.Flags().StringVar(&discoverType, "type", "all", "Local discovery type: usb, lan, bluetooth, external, mesh, all")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Second, "Scan once for this duration then exit")

	return cmd
}

// Prepare once before the first LAN probe, mesh read or TUI auth snapshot.
// Only the selected sign-in can authorize renewal, never a discovered device.
func prepareDiscoveryCertificate(ctx context.Context, opts discovery.DiscoveryOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !shouldProbeUSBDirect(opts) && !includeMeshDiscovery(opts) {
		return nil
	}
	cfg, err := config.Load()
	if err != nil {
		return nil
	}
	auth, err := config.ResolveAuth(cfg, "", nil)
	if err != nil || auth.OAuthIssuer == "" || auth.ServiceAccount != "" || auth.RefreshToken == "" {
		return nil
	}
	if !authCertExpired(auth) || auth.Certificates[0].TenantUUID() == "" {
		return nil
	}

	// Keep local discovery available offline. A failed save after token
	// rotation must still stop the command, as must caller cancellation.
	refresh, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = prepareDefaultCloudCertificate(refresh, auth)
	var persistence certificatePersistenceError
	if errors.As(err, &persistence) {
		return err
	}
	return ctx.Err()
}

// externalProvidersFn is a seam over providers.AllProviders so tests can supply
// fakes; production never reassigns it (the same convention as lanStreamFn).
// It covers only which providers are scanned — externalProviderDisplayName
// still reads the real registry, so a test with fake providers should assert on
// device rows rather than on rendered Type labels.
var externalProvidersFn = providers.AllProviders

// externalDiscoveryProviders returns the providers `wendy discover` scans, in
// registration order: every registered provider (not just the available ones,
// so devices are discoverable even when the build toolchain isn't installed),
// minus local run targets (this machine, Docker/OrbStack, Apple Container)
// unless includeLocal — see providers.ShowLocalDevices — so the table lists
// separate WendyOS devices by default.
//
// The single definition is shared by the JSON, one-shot and continuous paths so
// they can never disagree about which providers exist.
func externalDiscoveryProviders(includeLocal bool) []providers.DeviceProvider {
	all := externalProvidersFn()
	kept := make([]providers.DeviceProvider, 0, len(all))
	for _, p := range all {
		if !includeLocal && providers.IsLocalProviderKey(p.Key()) {
			continue
		}
		kept = append(kept, p)
	}
	return kept
}

// discoverExternalDevices queries providers for their devices in one shot. The
// continuous TUI does not use this — see discoverModel.startExternalStream.
func discoverExternalDevices(ctx context.Context, includeLocal bool) []models.ExternalDevice {
	return discoverExternalDevicesReporting(ctx, includeLocal, nil)
}

// discoverExternalDevicesReporting is discoverExternalDevices that also passes
// skipped (when non-nil) each runtime left out because it did not answer
// within the discovery bound (providers.ProbeTimeoutError) — unlike a runtime
// that is not running, that one may well be there, just slow.
func discoverExternalDevicesReporting(ctx context.Context, includeLocal bool, skipped func(error)) []models.ExternalDevice {
	var all []models.ExternalDevice
	for _, p := range externalDiscoveryProviders(includeLocal) {
		devices, err := p.DiscoverDevices(ctx)
		if err != nil {
			var slow *providers.ProbeTimeoutError
			if skipped != nil && errors.As(err, &slow) {
				skipped(err)
			}
			continue
		}
		all = append(all, devices...)
	}
	return all
}

// shouldIncludeExternal returns true if the discovery type filter includes external devices.
func shouldIncludeExternal(opts discovery.DiscoveryOptions) bool {
	if len(opts.Types) == 0 {
		return true // "all"
	}
	for _, t := range opts.Types {
		if t == models.InterfaceExternal {
			return true
		}
	}
	return false
}

func discoverJSON(ctx context.Context, opts discovery.DiscoveryOptions) error {
	var browse lanBrowseErrors
	opts.LAN.OnBackendError = browse.record
	collection, err := discoverLocalTargets(ctx, opts)
	if err != nil {
		return fmt.Errorf("discovery failed: %w", err)
	}

	annotateLANUSBFromEthernet(collection)
	sortLANDevicesForDiscover(collection.LANDevices)

	if shouldIncludeExternal(opts) {
		// JSON output always includes local run targets (see newDiscoverCmd).
		var skipped []error
		collection.ExternalDevices = discoverExternalDevicesReporting(ctx, true, func(err error) { skipped = append(skipped, err) })
		warnSkippedRuntimes(os.Stderr, skipped)
	}

	warning, err := lanBrowseOutcome(collection, browse.first())
	if err != nil {
		return err
	}
	if warning != "" {
		fmt.Fprintln(os.Stderr, warning)
	}

	data, err := json.MarshalIndent(collection, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling results: %w", err)
	}
	fmt.Println(string(data))
	return nil
}

// warnSkippedRuntimes prints one stderr line per runtime a scan left out
// because it did not answer in time (see discoverExternalDevicesReporting).
func warnSkippedRuntimes(w io.Writer, skipped []error) {
	for _, err := range skipped {
		fmt.Fprintf(w, "Warning: %v; it is not listed.\n", err)
	}
}

// discoverOnceScan is discoverOnce's scan: the collection, plus the runtimes
// left out because they did not answer in time.
func discoverOnceScan(ctx context.Context, opts discovery.DiscoveryOptions, includeLocal bool) (*models.DevicesCollection, []error, error) {
	collection, err := discoverLocalTargets(ctx, opts)
	if err != nil {
		return collection, nil, err
	}
	annotateLANUSBFromEthernet(collection)
	sortLANDevicesForDiscover(collection.LANDevices)
	var skipped []error
	if shouldIncludeExternal(opts) {
		collection.ExternalDevices = discoverExternalDevicesReporting(ctx, includeLocal, func(err error) { skipped = append(skipped, err) })
	}
	return collection, skipped, nil
}

// discoverOnce runs a single scan with the given timeout and prints results.
// includeLocal surfaces local run targets that are hidden by default.
func discoverOnce(ctx context.Context, opts discovery.DiscoveryOptions, includeLocal bool) error {
	s := tui.NewSpinner("Scanning for WendyOS devices...")

	// Set by the scan goroutine, read once the TUI is done; p.Run can also
	// return early (Ctrl-C) while the scan is still running, hence the lock.
	var skippedMu sync.Mutex
	var skipped []error
	work := func() tea.Msg {
		collection, skippedByScan, err := discoverOnceScan(ctx, opts, includeLocal)
		skippedMu.Lock()
		skipped = skippedByScan
		skippedMu.Unlock()
		return tui.SpinnerDoneMsg{Result: collection, Err: err}
	}

	p := tui.NewProgressProgram(s)
	go func() {
		p.Send(work())
	}()

	finalModel, err := tui.RunProgram(p)
	if err != nil {
		return fmt.Errorf("TUI error: %w", err)
	}
	// After the table (or "No devices found."), like --json's warning.
	defer func() {
		skippedMu.Lock()
		defer skippedMu.Unlock()
		warnSkippedRuntimes(os.Stderr, skipped)
	}()

	model := finalModel.(tui.SpinnerModel)
	result, spinErr := model.Result()
	if spinErr != nil {
		return spinErr
	}

	collection, ok := result.(*models.DevicesCollection)
	if !ok || collection == nil || collection.IsEmpty() {
		fmt.Println("No devices found.")
		fmt.Println(noDevicesHint())
		return nil
	}

	fmt.Print(renderDeviceTable(collection))
	return nil
}

// noDevicesHint returns short, OS-appropriate guidance shown when discovery
// finds nothing. mDNS discovery needs multicast on the path; on Linux the
// browse uses Avahi (or raw multicast) and is commonly defeated by a stopped
// avahi-daemon or a firewall blocking UDP 5353.
func noDevicesHint() string {
	if runtime.GOOS == "linux" {
		return "Hints:\n" +
			"  • Is avahi-daemon running?   systemctl status avahi-daemon\n" +
			"  • Firewall blocking mDNS?    sudo ufw allow 5353/udp   (if ufw is active)\n" +
			"  • USB-tethered device?       re-run 'wendy discover' and accept the USB setup prompt\n" +
			"  • Or connect directly by IP: wendy device connect <ip>:50051"
	}
	return "Hints:\n" +
		"  • Device powered on and on the same network (or USB-tethered).\n" +
		"  • mDNS uses UDP 5353 — make sure a firewall isn't blocking it.\n" +
		"  • Or connect directly by IP: wendy device connect <ip>:50051"
}

// discoverContinuous runs scans in a loop, refreshing the table until Ctrl+C.
// includeLocal surfaces local run targets that are hidden by default.
func discoverContinuous(ctx context.Context, opts discovery.DiscoveryOptions, includeLocal bool) error {
	cfg, err := config.Load()
	if err != nil {
		cfg = nil
	}
	cloudAuth := devicePickerInitialAuth(cfg)
	var createReq *errCreateSimulator
	var startReq *errStartSimulator
	// Resume the tab that opened the login, organization, or simulator prompt.
	openOn := devicePickerLocalTab
	var flash simulatorFlash
	for {
		err := discoverContinuousWithCloudAuth(ctx, opts, includeLocal, cloudAuth, defaultOrgForCloudAuth(cfg, cloudAuth), openOn, flash)
		flash = simulatorFlash{}
		switch {
		case errors.Is(err, errDevicePickerLogin):
			openOn = devicePickerCloudTab
			if err := relogin(ctx, cloudAuth); err != nil {
				return err
			}
			cfg, err = config.Load()
			if err != nil {
				return fmt.Errorf("loading config after login: %w", err)
			}
			cloudAuth = devicePickerInitialAuth(cfg)
		case errors.As(err, &createReq):
			// The TUI is gone by now, so the prompt and the download's own
			// progress program have the terminal to themselves. Same helper the
			// run picker uses, so "c" does the same thing in both views.
			name := createReq.name
			createReq = nil
			if createErr := createSimulator(name); createErr != nil {
				if errors.Is(createErr, ErrUserCancelled) {
					openOn = devicePickerSimulatorTab
					continue
				}
				return createErr
			}
			openOn = devicePickerSimulatorTab
		case errors.As(err, &startReq):
			// Same hand-off as create: the boot, the agent wait and the first
			// robot build draw their own progress with the TUI gone, then the
			// view comes back on the tab with the outcome on its status line.
			name := startReq.name
			startReq = nil
			openOn = devicePickerSimulatorTab
			flash = simulatorStartOutcome(name, startSimulatorFn(ctx, name))
			if ctx.Err() != nil {
				// Ctrl+C outside any TUI cancels the command, not just the start.
				return ErrUserCancelled
			}
		case errors.Is(err, errDevicePickerSwitchOrg):
			openOn = devicePickerCloudTab
			cfg, err = config.Load()
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}
			picked, freshCfg, pickErr := switchCloudOrganization(ctx, cfg)
			if errors.Is(pickErr, ErrUserCancelled) {
				continue
			}
			if pickErr != nil {
				return pickErr
			}
			cloudAuth = picked
			cfg = freshCfg
		default:
			return err
		}
	}
}

func defaultOrgForCloudAuth(cfg *config.Config, auth *config.AuthConfig) int32 {
	if cfg == nil {
		return 0
	}
	if cfg.DefaultOrgID != 0 {
		return cfg.DefaultOrgID
	}
	if auth != nil && auth.Name != "" && cfg.CurrentContext == auth.Name {
		return cloudAuthOrgID(auth)
	}
	return 0
}

func discoverContinuousWithCloudAuth(ctx context.Context, opts discovery.DiscoveryOptions, includeLocal bool, cloudAuth *config.AuthConfig, defaultOrg int32, openOn devicePickerTab, flash simulatorFlash) error {
	opts.Timeout = 3 * time.Second // per-scan timeout
	discoverCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	local := newDiscoverModel(discoverCtx, opts, includeLocal)
	m := newDiscoverTabsModel(discoverCtx, local, cloudAuth, defaultOrg, openOn).withSimulatorFlash(flash)
	// Alt screen: the table grows to fill the window, and the alternate
	// buffer restores the user's terminal content when the TUI exits.
	p := tea.NewProgram(m, tea.WithAltScreen())
	finalModel, err := tui.RunProgram(p)
	if err != nil {
		return fmt.Errorf("TUI error: %w", err)
	}
	dm, ok := finalModel.(discoverTabsModel)
	if !ok {
		return fmt.Errorf("discover TUI returned unexpected model %T", finalModel)
	}
	switch dm.action {
	case devicePickerLogin:
		return errDevicePickerLogin
	case devicePickerSwitchOrg:
		return errDevicePickerSwitchOrg
	case devicePickerCreateVM:
		return &errCreateSimulator{name: dm.createVMName}
	case devicePickerStartVM:
		return &errStartSimulator{name: dm.startVMName}
	}
	return nil
}

// --- Bubble Tea model for continuous discovery ---
// Each discovery type (USB, Ethernet, LAN, Bluetooth, External) runs as an
// independent tea.Cmd so results stream in as soon as each completes.

type usbScanMsg struct {
	devices []models.USBDevice
	lite    []models.ExternalDevice
}
type ethScanMsg struct{ devices []models.EthernetInterface }
type btScanMsg struct {
	devices []models.BluetoothDevice
	err     error
}

// External discovery runs one independent cmd chain per provider, so every
// message names the provider it belongs to — the provider value itself, so
// Update can re-arm without a key-to-provider lookup. A provider implementing
// providers.ContinuousDiscoverer is consumed as a stream (Start/Snapshot/End),
// everything else is polled (extScanMsg); see discoverModel.Init.

// extScanMsg carries one provider's DiscoverDevices snapshot (polling path).
type extScanMsg struct {
	provider providers.DeviceProvider
	devices  []models.ExternalDevice
}

// extStreamStartMsg reports that a provider's continuous discovery started. It
// carries no devices: the first snapshot may be a long way off — a provider with
// nothing to report emits nothing at all (see MicroWendyProvider.streamDevices,
// which never emits an empty union) — and the TUI needs to know the stream is
// live before then.
type extStreamStartMsg struct {
	provider providers.DeviceProvider
	ch       <-chan []models.ExternalDevice
}

// extStreamSnapshotMsg carries one snapshot off a provider's stream, plus the
// channel it came from so Update can re-arm the wait (mirrors lanEventMsg).
type extStreamSnapshotMsg struct {
	provider providers.DeviceProvider
	devices  []models.ExternalDevice
	ch       <-chan []models.ExternalDevice
}

// extStreamEndMsg reports that a provider's stream is over — it never started,
// or it closed. Discovery for that provider stops there: the rows it found stay
// listed, and nothing takes over. The two causes share one message because they
// call for the same thing, doing nothing.
type extStreamEndMsg struct{ provider providers.DeviceProvider }

// lanEventMsg carries one event off the LAN discovery stream (see
// discovery.StreamLAN), plus the channel it came from so Update can re-arm
// waitLANEvent and keep draining it.
type lanEventMsg struct {
	ev discovery.LANEvent
	ch <-chan discovery.LANEvent
}

// waitLANEvent returns a tea.Cmd that blocks for the next event on ch. A
// closed channel (the stream session ended) yields a nil message, which
// bubbletea silently drops — Update does not re-arm in that case.
func waitLANEvent(ch <-chan discovery.LANEvent) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return nil
		}
		return lanEventMsg{ev: ev, ch: ch}
	}
}

// waitExternalSnapshot returns a tea.Cmd that blocks for the next snapshot on
// ch, reporting a close as extStreamEndMsg — explicitly, rather than the nil
// message waitLANEvent returns, so the model stops counting this provider as a
// live BLE source (see discoverModel.bleWarningLine).
//
// A close ends discovery for this provider: nothing takes over. The
// ContinuousDiscoverer doc suggests falling back to DiscoverDevices, and
// discoverProviderForPicker does, but that call cannot see BLE at all (see
// MicroWendyProvider.DiscoverDevices) — for a BLE-capable provider the
// "fallback" would discard the coverage the stream existed to provide, and buy
// back a scan whose every cycle costs a 3s browse and an idle wait. Keeping the
// rows the stream already found is the better trade.
func waitExternalSnapshot(p providers.DeviceProvider, ch <-chan []models.ExternalDevice) tea.Cmd {
	return func() tea.Msg {
		devices, ok := <-ch
		if !ok {
			return extStreamEndMsg{provider: p}
		}
		return extStreamSnapshotMsg{provider: p, devices: devices, ch: ch}
	}
}

// discoverDeviceInfo is the JSON structure copied to the clipboard.
type discoverDeviceInfo struct {
	Mesh         *models.MeshDevice   `json:"mesh,omitempty"`
	ProbeFailure *models.ProbeFailure `json:"probeFailure,omitempty"`
	ID           int32                `json:"id,omitempty"`
	Name         string               `json:"name"`
	Type         string               `json:"type"`
	USB          string               `json:"usb,omitempty"`
	Address      string               `json:"address"`
	Version      string               `json:"version,omitempty"`
	Provisioned  string               `json:"provisioned,omitempty"`
}

type discoverTableItem struct {
	picker       tui.PickerItem
	info         discoverDeviceInfo
	selectionKey string
	// lanKey is the discovery cache identity used to merge LAN rows and track
	// their probe state. lanPinKey identifies the same row's update target.
	lanKey    string
	lanPinKey string
}

// flashClearMsg is sent after a delay to clear the flash message.
type flashClearMsg struct{}

// discoverUpdateDoneMsg is sent when a background device update completes.
type discoverUpdateDoneMsg struct {
	deviceName    string
	assetID       int32
	cloudAssetKey string
	err           error
	// note carries a non-error outcome that is not a successful update, e.g.
	// the device already running the release we would install.
	note string
	// version is the probe taken while deciding, set only alongside note so a
	// caller can refresh a cached row it would otherwise leave stale.
	version *agentpb.GetAgentVersionResponse
}

// bleRetentionPeriod is how long a BLE device stays visible after it was last
// seen in a scan. BLE scans are lossy (devices may miss a scan cycle even when
// in range), so we keep results around longer than a single scan window.
const bleRetentionPeriod = 30 * time.Second

type discoverModel struct {
	search             tui.NameSearch
	ctx                context.Context
	opts               discovery.DiscoveryOptions
	collection         *models.DevicesCollection
	tableItems         []discoverTableItem  // cached by refreshTable; row order matches the table
	bleSeen            map[string]time.Time // device ID -> time last seen in a BLE scan
	liteUSB            *discovery.SerialDiscovery
	usbInterval        increasingRefreshInterval
	ethernetInterval   increasingRefreshInterval
	table              tui.BubbleTable
	quitting           bool
	hasResults         bool
	err                error
	includeExternal    bool
	windowWidth        int
	windowHeight       int
	bleWarning         string
	flashMessage       string
	flashIsError       bool
	updatingDeviceName string                    // non-empty while a background update is running
	spinner            spinner.Model             // animates Agent/OS cells while LAN probes run
	probe              map[string]tui.ProbeState // LAN display name (lowercased) -> probe state
	includeLocal       bool                      // surface local run targets hidden by default

	// External discovery state, one entry per provider. extProviders fixes the
	// set (and its order) for the model's lifetime; the maps are keyed by
	// provider key.
	//
	// The maps are shared across model copies, as bleSeen and probe are, and
	// only Update touches them — so access stays single-threaded. The rule that
	// keeps it that way: no tea.Cmd closure may read them. The scan/stream cmds
	// capture m by value and touch only m.ctx.
	extProviders []providers.DeviceProvider
	extDevices   map[string][]models.ExternalDevice    // latest snapshot per provider
	extStreaming map[string]bool                       // provider has a live continuous stream
	extIntervals map[string]*increasingRefreshInterval // poll ramp, per polled provider
}

func newDiscoverModel(ctx context.Context, opts discovery.DiscoveryOptions, includeLocal bool) discoverModel {
	m := discoverModel{
		ctx:             ctx,
		opts:            opts,
		collection:      &models.DevicesCollection{},
		bleSeen:         make(map[string]time.Time),
		table:           newDiscoverTable(true),
		includeExternal: shouldIncludeExternal(opts),
		includeLocal:    includeLocal,
		// Empty style so View() yields a bare frame rune for the plain table
		// cells (matches tui.newProbeSpinner).
		spinner: spinner.New(spinner.WithSpinner(spinner.Dot)),
		probe:   make(map[string]tui.ProbeState),
		// Always non-nil: Update writes to these unconditionally, and a write to
		// a nil map panics.
		extDevices:   make(map[string][]models.ExternalDevice),
		extStreaming: make(map[string]bool),
		extIntervals: make(map[string]*increasingRefreshInterval),
	}
	if !m.includeExternal && m.shouldDiscover(models.InterfaceUSB) {
		m.liteUSB = discovery.NewSerialDiscovery()
	}
	if m.includeExternal {
		m.extProviders = externalDiscoveryProviders(includeLocal)
		for _, p := range m.extProviders {
			// Pre-populated so a provider's ramp is addressable before its first
			// poll — every provider has its own, because N cmd chains sharing one
			// would each advance the same counter and reach the ceiling early.
			m.extIntervals[p.Key()] = &increasingRefreshInterval{}
		}
	}
	m.refreshTable()
	return m
}

func (m discoverModel) shouldDiscover(t models.InterfaceType) bool {
	if len(m.opts.Types) == 0 {
		return true
	}
	for _, ot := range m.opts.Types {
		if ot == t {
			return true
		}
	}
	return false
}

func (m discoverModel) scanUSB() tea.Cmd {
	return func() tea.Msg {
		devices, _ := discovery.DiscoverUSB(m.ctx)
		msg := usbScanMsg{devices: devices}
		if m.liteUSB != nil {
			msg.lite = providers.DiscoverLiteUSB(m.ctx, m.liteUSB)
		}
		return msg
	}
}

func (m discoverModel) scanEthernet() tea.Cmd {
	return func() tea.Msg {
		devices, _ := discovery.DiscoverEthernet(m.ctx)
		return ethScanMsg{devices: devices}
	}
}

// startLANStream begins a StreamLAN session and returns the tea.Cmd that
// waits for its first event. The engine emits cached rows instantly (so a
// device seen in a prior run appears with no delay), then live sightings and
// probe outcomes, and handles its own offline detection and retry — this
// model just mirrors whatever it reports. Prober must be set: with a nil
// Prober a cached row can never be confirmed offline.
func (m discoverModel) startLANStream() tea.Cmd {
	events := lanStreamFn(m.ctx, cliLANStreamOptions(m.ctx))
	return waitLANEvent(events)
}

func (m discoverModel) scanBluetooth() tea.Cmd {
	return func() tea.Msg {
		activeScan := len(m.opts.Types) == 0 || len(m.opts.Types) == 1
		devices, err := discovery.DiscoverBluetooth(m.ctx, activeScan)
		return btScanMsg{devices: devices, err: err}
	}
}

// startExternalStream starts one provider's continuous discovery, yielding
// extStreamStartMsg or, if it cannot start, extStreamEndMsg. It deliberately
// does not wait on the channel: a provider with nothing to report emits nothing
// at all, so waiting here would leave "the stream is live" and "the stream never
// started" indistinguishable.
func (m discoverModel) startExternalStream(p providers.DeviceProvider, cd providers.ContinuousDiscoverer) tea.Cmd {
	ctx := m.ctx
	return func() tea.Msg {
		ch, err := cd.DiscoverDevicesContinuous(ctx)
		if err != nil {
			return extStreamEndMsg{provider: p}
		}
		return extStreamStartMsg{provider: p, ch: ch}
	}
}

// scanExternalProvider runs one DiscoverDevices scan. An error yields no
// devices, matching discoverExternalDevices's behaviour of skipping a provider
// whose scan failed.
func (m discoverModel) scanExternalProvider(p providers.DeviceProvider) tea.Cmd {
	ctx := m.ctx
	return func() tea.Msg {
		devices, err := p.DiscoverDevices(ctx)
		if err != nil {
			devices = nil
		}
		return extScanMsg{provider: p, devices: devices}
	}
}

func (m discoverModel) Init() tea.Cmd {
	var cmds []tea.Cmd
	if includeMeshDiscovery(m.opts) {
		cmds = append(cmds, m.startMeshStream())
	}
	if m.shouldDiscover(models.InterfaceUSB) {
		cmds = append(cmds, m.scanUSB())
	}
	if m.shouldDiscover(models.InterfaceEthernet) {
		cmds = append(cmds, m.scanEthernet())
	}
	if m.shouldDiscover(models.InterfaceLAN) {
		cmds = append(cmds, m.startLANStream())
	}
	if m.shouldDiscover(models.InterfaceBluetooth) {
		cmds = append(cmds, m.scanBluetooth())
	}
	// Each provider gets its own cmd chain, and its transport is decided here,
	// once: a stream for a ContinuousDiscoverer, polling for everything else.
	// Neither ever falls back to the other (see waitExternalSnapshot). The type
	// assertion is free, so it belongs here rather than inside a cmd.
	for _, p := range m.extProviders {
		if cd, ok := p.(providers.ContinuousDiscoverer); ok {
			cmds = append(cmds, m.startExternalStream(p, cd))
			continue
		}
		cmds = append(cmds, m.scanExternalProvider(p))
	}
	cmds = append(cmds, m.spinner.Tick)
	return tea.Batch(cmds...)
}

func (m discoverModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.windowWidth = msg.Width
		m.windowHeight = msg.Height
		var cmd tea.Cmd
		m.table, cmd = m.table.Update(msg)
		m.refreshTable()
		return m, cmd
	case tea.KeyMsg:
		if m.search.HandleKey(msg, false) {
			m.refreshTable()
			return m, nil
		}
		switch msg.String() {
		case "q", "ctrl+c":
			m.quitting = true
			return m, tea.Quit
		case "enter":
			items := m.tableItems
			cursor := m.table.Cursor()
			if len(items) > 0 && cursor >= 0 && cursor < len(items) {
				m.flashMessage, m.flashIsError = copyDeviceJSON(items[cursor].info)
				return m, clearFlashAfter(5 * time.Second)
			}
			return m, nil
		case "a":
			items := m.tableItems
			if len(items) > 0 {
				var all []discoverDeviceInfo
				for _, item := range items {
					all = append(all, item.info)
				}
				m.flashMessage, m.flashIsError = copyDeviceJSON(all)
				if !m.flashIsError {
					m.flashMessage = "Copied all devices as JSON to clipboard."
				}
				return m, clearFlashAfter(5 * time.Second)
			}
			return m, nil
		case "u":
			if m.updatingDeviceName != "" {
				return m, nil // already updating
			}
			items := m.tableItems
			cursor := m.table.Cursor()
			if len(items) == 0 || cursor < 0 || cursor >= len(items) {
				return m, nil
			}
			item := items[cursor]
			if item.lanKey == "" || item.info.Address == "" {
				m.flashMessage = "Update is only supported for LAN devices."
				m.flashIsError = true
				return m, clearFlashAfter(3 * time.Second)
			}
			// Whether an update is needed is decided against the release
			// channel in startDeviceUpdateCmd, not against this CLI's version.
			m.updatingDeviceName = item.info.Name
			m.flashMessage = "Checking " + item.info.Name + "..."
			m.flashIsError = false
			return m, m.startDeviceUpdateCmd(item.info.Address, item.info.Name, item.lanPinKey)
		}
		var cmd tea.Cmd
		m.table, cmd = m.table.Update(msg)
		return m, cmd
	case meshSnapshotMsg:
		m.hasResults = true
		m.collection.MeshDevices, m.collection.MeshDiscovery = meshCollection(msg.snapshot)
		m.refreshTable()
		if msg.ch != nil {
			return m, waitMeshSnapshot(msg.ch)
		}
		return m, nil
	case usbScanMsg:
		if !m.includeExternal {
			m.collection.ExternalDevices = msg.lite
		}
		m.collection.USBDevices = msg.devices
		m.hasResults = true
		m.refreshTable()
		delay := m.usbInterval.delay(env.DiscoverUSBInterval())
		return m, delayThen(delay, m.scanUSB())
	case ethScanMsg:
		m.collection.EthernetInterfaces = msg.devices
		m.hasResults = true
		m.refreshTable()
		delay := m.ethernetInterval.delay(env.DiscoverEthernetInterval())
		return m, delayThen(delay, m.scanEthernet())
	case lanEventMsg:
		if msg.ev.Kind == discovery.LANCached || msg.ev.Kind == discovery.LANOffline {
			// Cache entries are probe candidates, not evidence that a device
			// is on this network. Only live confirmations belong in the table.
			return m, waitLANEvent(msg.ch)
		}
		if msg.ev.Kind == discovery.LANRetracted {
			// Listed, then found to be one of this machine's VMs: it belongs
			// on the Simulator tab, not here.
			m.removeLANDevice(discoverycache.Key(msg.ev.Device.ID, msg.ev.Device.DisplayName))
			m.refreshTable()
			return m, waitLANEvent(msg.ch)
		}
		// A superseded identity is this same device under a stale,
		// connect-minted hostname key; dropping it keeps one row per device.
		if msg.ev.Supersedes != "" {
			m.removeLANDevice(msg.ev.Supersedes)
		}
		m.upsertLANDevice(msg.ev.Device)
		// Keyed by the same identity upsertLANDevice merges rows by (TXT
		// device ID, falling back to display name) — not the display name
		// alone, which can collide across devices or change out from under a
		// single device, either of which would orphan/cross-wire this state.
		key := discoverycache.Key(msg.ev.Device.ID, msg.ev.Device.DisplayName)
		m.probe[key], _ = lanRowState(msg.ev)
		m.hasResults = true
		m.refreshTableReplacingLANKey(msg.ev.Supersedes, key)
		return m, waitLANEvent(msg.ch)
	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		if m.anyProbePending() {
			m.refreshTable()
		}
		return m, cmd
	case btScanMsg:
		now := time.Now()

		// Update last-seen timestamps for everything in this scan.
		for _, dev := range msg.devices {
			key := dev.ID
			if key == "" {
				key = dev.DisplayName
			}
			m.bleSeen[key] = now
		}

		// Build a merged list: fresh scan results (authoritative) plus any
		// previously-seen devices that are still within the retention window.
		inNewScan := make(map[string]bool, len(msg.devices))
		merged := make([]models.BluetoothDevice, 0, len(msg.devices))
		for _, dev := range msg.devices {
			merged = append(merged, dev)
			key := dev.ID
			if key == "" {
				key = dev.DisplayName
			}
			inNewScan[key] = true
		}
		for _, existing := range m.collection.BluetoothDevices {
			key := existing.ID
			if key == "" {
				key = existing.DisplayName
			}
			if !inNewScan[key] {
				if lastSeen, ok := m.bleSeen[key]; ok && now.Sub(lastSeen) < bleRetentionPeriod {
					merged = append(merged, existing)
				}
			}
		}

		m.collection.BluetoothDevices = merged
		m.hasResults = true
		m.refreshTable()
		if msg.err != nil {
			m.bleWarning = msg.err.Error()
			return m, nil // stop retrying BLE scans when unavailable
		}
		m.bleWarning = ""
		return m, m.scanBluetooth()
	case extScanMsg:
		m.setExternalDevices(msg.provider, msg.devices)
		m.hasResults = true
		m.refreshTable()
		return m, delayThen(m.externalDelay(msg.provider), m.scanExternalProvider(msg.provider))
	case extStreamStartMsg:
		m.extStreaming[msg.provider.Key()] = true
		// No devices to render yet, but a scan has reported back — that is all
		// hasResults means, and with a stream it is the only signal that ever
		// arrives when nothing is found.
		m.hasResults = true
		return m, waitExternalSnapshot(msg.provider, msg.ch)
	case extStreamSnapshotMsg:
		m.setExternalDevices(msg.provider, msg.devices)
		m.hasResults = true
		m.refreshTable()
		return m, waitExternalSnapshot(msg.provider, msg.ch)
	case extStreamEndMsg:
		m.extStreaming[msg.provider.Key()] = false
		m.hasResults = true
		// The last snapshot stays: nothing replaces a stream that ended, so
		// clearing here would just delete devices that are probably still there.
		// refreshTable anyway — the Bluetooth warning may become visible again.
		m.refreshTable()
		return m, nil
	case flashClearMsg:
		m.flashMessage = ""
		m.flashIsError = false
	case discoverUpdateDoneMsg:
		m.updatingDeviceName = ""
		m.flashMessage, m.flashIsError = discoverUpdateFlash(msg)
		return m, clearFlashAfter(10 * time.Second)
	}

	return m, nil
}

func delayThen(d time.Duration, cmd tea.Cmd) tea.Cmd {
	return func() tea.Msg {
		time.Sleep(d)
		return cmd()
	}
}

var (
	dimStyle        = lipgloss.NewStyle().Foreground(tui.ColorDim)
	scanStyle       = lipgloss.NewStyle().Foreground(tui.ColorPrimary)
	flashStyle      = lipgloss.NewStyle().Foreground(tui.ColorAccent)
	flashErrorStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("196")) // red
	hintWarnStyle   = lipgloss.NewStyle().Foreground(tui.ColorNotice)
)

func (m discoverModel) View() string {
	if m.quitting {
		return ""
	}

	hint := ""
	if selected := m.selectedHint(); selected != "" {
		hint = tui.WrapHint("  ⚠  "+selected, m.windowWidth)
	}

	var sb strings.Builder

	sb.WriteString(m.viewLine(scanStyle.Render("⟳ Scanning for WendyOS devices...")) + "\n")
	if m.search.Editing() {
		sb.WriteString(m.viewLine(m.search.Prompt()) + "\n")
	} else if m.updatingDeviceName != "" {
		// One keypress covers the channel check and the upload it may not reach,
		// so the wording has to fit both.
		sb.WriteString(m.viewLine(dimStyle.Render("  working on "+m.updatingDeviceName+"... (q quit)")) + "\n")
	} else {
		scrollHint := ""
		if m.canScrollTable() {
			scrollHint = ", ←/→ scroll"
		}
		sb.WriteString(m.viewLine(dimStyle.Render("  / search, ↑/↓ navigate"+scrollHint+", enter copy, a copy all, u update, q quit")) + "\n")
	}

	if state := m.collection.MeshDiscovery; state != nil && state.State != "not-connected" {
		suffix := ""
		if state.Truncated {
			suffix = " (incomplete snapshot)"
		}
		sb.WriteString(m.viewLine(dimStyle.Render("  Wendy Net: "+state.State+suffix)) + "\n")
	}
	if warning := m.bleWarningLine(); warning != "" {
		sb.WriteString(m.viewLine(dimStyle.Render("  Bluetooth: "+warning)) + "\n")
	}

	sb.WriteString("\n")

	if m.err != nil {
		sb.WriteString(m.viewLine(fmt.Sprintf("Error: %v", m.err)) + "\n")
	}

	if len(m.tableItems) == 0 && m.search.Editing() && m.hasResults {
		sb.WriteString(m.viewLine(dimStyle.Render("No matches.")) + "\n")
	} else if !m.collection.IsEmpty() {
		sb.WriteString(tui.ColorizeProbeGlyphs(m.tableView()) + "\n")
		sb.WriteString(m.viewLine(dimStyle.Render("  "+tui.DeviceTableLegend(discoverPickerItems(m.tableItems)))) + "\n")
		if hint != "" {
			sb.WriteString(hintWarnStyle.Render(hint) + "\n")
		}
	} else if m.hasResults {
		sb.WriteString(m.viewLine(dimStyle.Render("No devices found yet...")) + "\n")
	}

	if m.flashMessage != "" {
		style := flashStyle
		if m.flashIsError {
			style = flashErrorStyle
		} else if m.updatingDeviceName != "" {
			style = scanStyle
		}
		sb.WriteString("\n" + m.viewLine(style.Render("  "+m.flashMessage)) + "\n")
	}

	return sb.String()
}

// anyProbePending reports whether any LAN device still has a probe in flight.
func (m discoverModel) anyProbePending() bool {
	for _, st := range m.probe {
		if st == tui.ProbePending {
			return true
		}
	}
	return false
}

// upsertLANDevice merges dev into m.collection.LANDevices, keyed by
// discoverycache.Key(dev.ID, dev.DisplayName) — the same identity the on-disk
// cache uses. A device already present is replaced in place so updates never
// add another row for the same physical device; an unseen device is appended.
func (m *discoverModel) upsertLANDevice(dev models.LANDevice) {
	key := discoverycache.Key(dev.ID, dev.DisplayName)
	for i := range m.collection.LANDevices {
		if discoverycache.Key(m.collection.LANDevices[i].ID, m.collection.LANDevices[i].DisplayName) == key {
			m.collection.LANDevices[i] = dev
			sortLANDevicesForDiscover(m.collection.LANDevices)
			return
		}
	}
	m.collection.LANDevices = append(m.collection.LANDevices, dev)
	sortLANDevicesForDiscover(m.collection.LANDevices)
}

// removeLANDevice drops the row for a cache identity the discovery engine has
// superseded — a connect-minted, hostname-derived row replaced by the same
// device's real TXT identity (discovery.LANEvent.Supersedes) — so one physical
// device never occupies two rows.
func (m *discoverModel) removeLANDevice(key string) {
	for i := range m.collection.LANDevices {
		if discoverycache.Key(m.collection.LANDevices[i].ID, m.collection.LANDevices[i].DisplayName) == key {
			m.collection.LANDevices = append(m.collection.LANDevices[:i], m.collection.LANDevices[i+1:]...)
			break
		}
	}
	delete(m.probe, key)
}

// setExternalDevices replaces one provider's contribution to the device list
// and rebuilds collection.ExternalDevices from every provider's latest
// snapshot, so one provider reporting never reorders or drops another's rows.
//
// The result is a fresh slice, not one appended to in place: the collection
// must not share a backing array with a provider's own snapshot (a provider is
// free to reuse its buffer) nor with a previous refresh's slice, which
// MergedDevices takes pointers into.
func (m *discoverModel) setExternalDevices(p providers.DeviceProvider, devices []models.ExternalDevice) {
	m.extDevices[p.Key()] = devices

	total := 0
	for _, prov := range m.extProviders {
		total += len(m.extDevices[prov.Key()])
	}
	all := make([]models.ExternalDevice, 0, total)
	for _, prov := range m.extProviders {
		all = append(all, m.extDevices[prov.Key()]...)
	}
	m.collection.ExternalDevices = all
}

// externalDelay returns how long to wait before polling p again, ramping that
// provider's own interval toward env.DiscoverExternalInterval().
func (m *discoverModel) externalDelay(p providers.DeviceProvider) time.Duration {
	key := p.Key()
	interval := m.extIntervals[key]
	if interval == nil {
		interval = &increasingRefreshInterval{}
		m.extIntervals[key] = interval
	}
	return interval.delay(env.DiscoverExternalInterval())
}

// anyContinuousStreamLive reports whether any provider is currently streaming
// discovery results.
func (m discoverModel) anyContinuousStreamLive() bool {
	for _, live := range m.extStreaming {
		if live {
			return true
		}
	}
	return false
}

// bleWarningLine returns the Bluetooth warning to render, or "" while a
// continuous provider stream is live. Those are the providers whose transports
// have no end of their own — mDNS and Bluetooth (see
// providers.ContinuousDiscoverer) — and today the wendy-lite stream is the
// CLI's only working BLE scan, so reporting the retired legacy scanner as a gap
// would be actively misleading: BLE rows would be listed under a warning saying
// Bluetooth discovery is disabled.
func (m discoverModel) bleWarningLine() string {
	if m.anyContinuousStreamLive() {
		return ""
	}
	return m.bleWarning
}

func (m *discoverModel) refreshTable() {
	m.refreshTableReplacingLANKey("", "")
}

func (m *discoverModel) refreshTableReplacingLANKey(previousLANKey, newLANKey string) {
	previousCursor := m.table.Cursor()
	var selectedKey string
	if previousCursor >= 0 && previousCursor < len(m.tableItems) {
		item := m.tableItems[previousCursor]
		if discoverRowIndex(m.tableItems, item.selectionKey) == previousCursor {
			selectedKey = item.selectionKey
			if previousLANKey != "" && item.lanKey == previousLANKey {
				selectedKey = "lan:" + newLANKey
			}
		}
	}
	m.tableItems = tui.FilterByName(discoverTableItems(m.collection), m.search, func(item discoverTableItem) string { return item.picker.Name })
	// Stamp each LAN row with its probe state (and the current spinner frame
	// while connecting) so the Agent/OS columns animate / show the error glyph.
	frame := m.spinner.View()
	for i := range m.tableItems {
		if m.tableItems[i].lanKey == "" {
			continue
		}
		st := m.probe[m.tableItems[i].lanKey]
		m.tableItems[i].picker.Probe = st
		if st == tui.ProbePending {
			m.tableItems[i].picker.ProbeFrame = frame
			// Still connecting: don't show the probe-failure hint yet.
			m.tableItems[i].picker.Hint = ""
		}
	}
	pickerItems := discoverPickerItems(m.tableItems)
	cols, rows := tui.PickerDeviceTableData(pickerItems, "", false)
	// The marker column comes and goes with the provisioned glyphs, and bubbles
	// re-renders the current rows against new columns: clear them first.
	if len(cols) != len(m.table.Columns()) {
		m.table.SetRows(nil)
	}
	m.table.SetColumns(cols)
	m.table.SetRows(rows)
	if len(rows) > 0 {
		cursor := discoverRowIndex(m.tableItems, selectedKey)
		if cursor < 0 {
			cursor = min(max(previousCursor, 0), len(rows)-1)
		}
		if cursor != m.table.Cursor() {
			m.table.SetCursor(cursor)
		}
	}
	m.table.SetWidth(tui.PickerTableWidth(m.table.Columns()))
	height := m.windowHeight
	if height > 0 {
		height = max(1, height-tui.PickerHintHeight(pickerItems, m.windowWidth, "  ⚠  "))
	}
	m.table.SetHeight(tui.PickerTableHeight(len(rows), height))
}

// An absent or ambiguous identity falls back to the previous row position.
func discoverRowIndex(items []discoverTableItem, key string) int {
	if key == "" {
		return -1
	}
	found := -1
	for i, item := range items {
		if item.selectionKey == key {
			if found >= 0 {
				return -1
			}
			found = i
		}
	}
	return found
}

// selectedHint returns the hint for the highlighted table row, e.g. the
// probe failure and suggested recovery steps.
func (m discoverModel) selectedHint() string {
	cursor := m.table.Cursor()
	if cursor < 0 || cursor >= len(m.tableItems) {
		return ""
	}
	return strings.TrimSpace(m.tableItems[cursor].picker.Hint)
}

func (m discoverModel) viewLine(line string) string {
	if m.windowWidth <= 0 {
		return line
	}
	return tui.CropANSIView(line, 0, m.windowWidth)
}

func (m discoverModel) tableView() string {
	return m.table.View()
}

func (m discoverModel) canScrollTable() bool {
	return m.table.CanScroll()
}

func (m discoverModel) tableViewportWidth() int {
	if width := m.table.ViewportWidth(); width > 0 {
		return width
	}
	return tui.PickerTableWidth(m.table.Columns())
}

func (m discoverModel) startDeviceUpdateCmd(addr, name, pinKey string) tea.Cmd {
	ctx := m.ctx
	if pinKey == "" {
		pinKey = cliDial.PinKeyForAddr(addr)
	}
	return func() tea.Msg {
		latestVer, _, err := resolveAgentVersionFn(false)
		if err != nil {
			return discoverUpdateDoneMsg{deviceName: name, err: fmt.Errorf("resolving agent version: %w", err)}
		}
		conn, _, err := cliDial.ConnectKeyed(ctx, addr, pinKey)
		if err != nil {
			return discoverUpdateDoneMsg{deviceName: name, err: fmt.Errorf("connecting to device: %w", err)}
		}
		versionResp, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
		if err != nil {
			conn.Close()
			return discoverUpdateDoneMsg{deviceName: name, err: fmt.Errorf("querying device: %w", err)}
		}
		if note := agentAlreadyAtReleaseNote(name, versionResp.GetVersion(), latestVer); note != "" {
			conn.Close()
			return discoverUpdateDoneMsg{deviceName: name, note: note}
		}
		arch := versionResp.GetCpuArchitecture()
		if arch == "" {
			conn.Close()
			return discoverUpdateDoneMsg{deviceName: name, err: fmt.Errorf("device did not report CPU architecture")}
		}
		osName := versionResp.GetOs()

		binaryData, actualVer, _, err := resolveAgentArtifact(ctx, osName, arch, false)
		if err != nil {
			conn.Close()
			return discoverUpdateDoneMsg{deviceName: name, err: fmt.Errorf("resolving agent binary: %w", err)}
		}
		if err := agentupgrade.CheckDarwinArtifactVersion(osName, latestVer, actualVer); err != nil {
			conn.Close()
			return discoverUpdateDoneMsg{deviceName: name, err: err}
		}

		h := sha256.Sum256(binaryData)
		sha256Hash := hex.EncodeToString(h[:])

		if err := deviceUpdateUpload(ctx, conn.AgentService, binaryData, sha256Hash); err != nil {
			conn.Close()
			return discoverUpdateDoneMsg{deviceName: name, err: fmt.Errorf("uploading: %w", err)}
		}
		conn.Close() // agent is restarting

		newConn, err := waitForAgentRestartKeyed(ctx, addr, pinKey)
		if err != nil {
			if versionResp.GetSupervision() == nil {
				return discoverUpdateDoneMsg{deviceName: name, err: fmt.Errorf("waiting for restart: %w", err)}
			}
			// A trial that never listens is replaced only at its deadline.
			newConn = nil
		}
		reconnect := func(ctx context.Context) (*grpcclient.AgentConnection, error) {
			return waitForAgentRestartKeyed(ctx, addr, pinKey)
		}
		_, newConn, err = awaitAgentVerdict(ctx, newConn, reconnect, sha256Hash, func() {})
		newConn.Close()
		return discoverUpdateDoneMsg{deviceName: name, err: err}
	}
}

// --- shared table rendering ---

func renderDeviceTable(collection *models.DevicesCollection) string {
	items := discoverTableItems(collection)
	pickerItems := discoverPickerItems(items)
	cols, rows := tui.PickerDeviceTableData(pickerItems, "", false)
	if len(rows) == 0 {
		return ""
	}

	t := newDiscoverTable(false)
	t.SetColumns(cols)
	t.SetRows(rows)
	t.SetWidth(tui.PickerTableWidth(t.Columns()))
	t.SetHeight(max(len(rows)+1, 1))

	result := t.View() + "\n" + dimStyle.Render("  "+tui.DeviceTableLegend(pickerItems)) + "\n"
	for _, item := range items {
		if item.picker.Hint != "" {
			result += "\n" + item.picker.Name + ": " + item.picker.Hint + "\n"
		}
	}
	return result
}

func newDiscoverTable(interactive bool) tui.BubbleTable {
	return tui.NewBubbleTable(interactive, nil)
}

// These back the `wendy cloud discover` table. The Address column is omitted:
// cloud devices are addressed by name/ID via the broker tunnel, so the IP adds
// noise. (The interactive `wendy discover` table uses tui.PickerDeviceTableData,
// not these.) The full address is still available in the clipboard JSON.
var (
	discoverTableHeaders   = []string{"Name", "Type", "Version"}
	discoverTableMinWidths = []int{12, 10, 10}
	discoverTableMaxWidths = []int{33, 20, 16}
)

var deviceTypeNames = map[string]string{
	"raspberry-pi-3":     "Raspberry Pi 3",
	"raspberry-pi-4":     "Raspberry Pi 4",
	"raspberry-pi-5":     "Raspberry Pi 5",
	"jetson-agx-orin":    "Jetson AGX Orin",
	"jetson-orin-nano":   "Jetson Orin Nano",
	"jetson-agx-thor":    "Jetson AGX Thor",
	"dragonwing-iq-8275": "Dragonwing IQ-8275",
	"dragonwing-iq-9075": "Dragonwing IQ-9075",
	"arduino-uno-q":      "Arduino UNO Q",
	"orange-pi-5-pro":    "Orange Pi 5 Pro",
	"x86_64":             "x86-64",
	"vm-arm64":           "ARM64 VM",
	"vm-x86-64":          "x86-64 VM",
}

func humanReadableDeviceType(dt string) string {
	if name, ok := deviceTypeNames[dt]; ok {
		return name
	}
	return dt
}

// humanReadableOSType builds a Type label from an os/architecture pair for
// machines with no board-specific device type (e.g. Mac agents, generic
// Linux hosts), falling back to whatever information is present.
func humanReadableOSType(os, arch string) string {
	osRaw := strings.TrimSpace(os)
	osNorm := strings.ToLower(osRaw)
	arch = humanReadableArch(arch)

	var label string
	switch osNorm {
	case "":
		return ""
	case "darwin", "macos":
		label = "macOS"
	case "windows":
		label = "Windows"
	case "wendyos", "edgeos":
		label = "WendyOS"
	case "linux", "ubuntu", "debian", "alpine", "raspbian":
		label = "Linux"
	default:
		label = osRaw
	}
	if arch != "" {
		return fmt.Sprintf("%s (%s)", label, arch)
	}
	return label
}

func humanReadableArch(arch string) string {
	arch = strings.ToLower(strings.TrimSpace(arch))
	switch arch {
	case "amd64", "x86_64":
		return "x86_64"
	case "arm64", "aarch64":
		return "arm64"
	default:
		return arch
	}
}

// lanProvisionedDisplay maps a LAN device's advertised mTLS state and access
// shape to the "Provisioned" column value. Non-LAN devices don't advertise
// this, so nil returns "".
func lanProvisionedDisplay(lan *models.LANDevice) string {
	if lan == nil {
		return ""
	}
	if lan.IsMTLS {
		return "Provisioned"
	}
	if lan.Access == "closed" {
		return "Closed"
	}
	return "Unprovisioned"
}

// agentBehindCLI reports whether agentVer is an older release than cliVer and
// should be flagged as outdated. A dev build on either side (see version.IsDev)
// is treated as the latest version, so a dev CLI never flags real agents and a
// dev agent is never flagged (WDY-1770). An empty agentVer is treated as
// unknown (not behind).
func agentBehindCLI(cliVer, agentVer string) bool {
	if agentVer == "" || version.IsDev(cliVer) || version.IsDev(agentVer) {
		return false
	}
	return version.CompareVersions(cliVer, agentVer) > 0
}

// cliBehindAgent reports whether cliVer is an older release than agentVer, with
// the same dev-build handling as agentBehindCLI.
func cliBehindAgent(cliVer, agentVer string) bool {
	if agentVer == "" || version.IsDev(cliVer) || version.IsDev(agentVer) {
		return false
	}
	return version.CompareVersions(cliVer, agentVer) < 0
}

// agentAlreadyAtReleaseNote returns a flash note when an explicit update would
// be a no-op: the agent already reports releaseVer or newer. Whether an update
// is needed is a question about the release channel, so it is never answered by
// comparing against this CLI's own version. A dev agent is never current here —
// an explicit update overwrites it with the release, as `wendy device update`
// does. An unknown version on either side means "attempt the update".
func agentAlreadyAtReleaseNote(deviceName, agentVer, releaseVer string) string {
	if releaseVer == "" || version.IsDev(agentVer) || !agentupgrade.VersionMatches(agentVer, releaseVer) {
		return ""
	}
	return fmt.Sprintf("%s is already at the latest release (%s).", deviceName, agentVer)
}

// discoverUpdateFlash renders the flash line for a finished update attempt.
func discoverUpdateFlash(msg discoverUpdateDoneMsg) (message string, isError bool) {
	switch {
	case msg.err != nil:
		return fmt.Sprintf("Update failed for %s: %v", msg.deviceName, msg.err), true
	case msg.note != "":
		return msg.note, false
	default:
		return fmt.Sprintf("Updated %s successfully.", msg.deviceName), false
	}
}

func discoverTableColumns(rows []bubbleTable.Row) []bubbleTable.Column {
	cols := make([]bubbleTable.Column, len(discoverTableHeaders))
	for i, title := range discoverTableHeaders {
		width := lipgloss.Width(title)
		for _, row := range rows {
			if i >= len(row) {
				continue
			}
			width = max(width, lipgloss.Width(row[i]))
		}
		width += 2
		width = max(width, discoverTableMinWidths[i])
		width = min(width, discoverTableMaxWidths[i])
		cols[i] = bubbleTable.Column{Title: title, Width: width}
	}
	return cols
}

func discoverTableWidth(cols []bubbleTable.Column) int {
	total := 0
	for _, col := range cols {
		total += col.Width + 2
	}
	return total
}

func discoverTableHeight(rowCount, windowHeight int, interactive bool) int {
	height := rowCount + 1
	if !interactive {
		return max(height, 1)
	}

	height = max(height, 4)
	if windowHeight > 0 {
		return min(height, max(windowHeight-4, 4))
	}
	return min(height, 12)
}

func sortLANDevicesForDiscover(devices []models.LANDevice) {
	sort.SliceStable(devices, func(i, j int) bool {
		iHasUSB := devices[i].USB != ""
		jHasUSB := devices[j].USB != ""
		if iHasUSB != jHasUSB {
			return iHasUSB
		}
		return strings.ToLower(devices[i].DisplayName) < strings.ToLower(devices[j].DisplayName)
	})
}

func annotateLANUSBFromEthernet(collection *models.DevicesCollection) {
	if collection == nil || len(collection.EthernetInterfaces) == 0 {
		return
	}

	byInterfaceName := make(map[string]models.EthernetInterface, len(collection.EthernetInterfaces))
	for _, iface := range collection.EthernetInterfaces {
		if iface.Name == "" {
			continue
		}
		byInterfaceName[strings.ToLower(iface.Name)] = iface
	}

	for i := range collection.LANDevices {
		dev := &collection.LANDevices[i]
		if dev.USB != "" {
			continue
		}
		interfaceName := dev.NetworkInterface
		if interfaceName == "" {
			interfaceName = interfaceNameFromScopedAddress(dev.IPAddress)
		}
		if interfaceName == "" {
			continue
		}
		if iface, ok := byInterfaceName[strings.ToLower(interfaceName)]; ok {
			dev.USB = ethernetInterfaceUSBSummary(iface)
		}
	}
}

// lanDeviceInterfaces returns the lower-cased names of the host interfaces
// that devices were seen on: the interface mDNS answered on and the zone of
// every scoped address.
func lanDeviceInterfaces(devices []models.LANDevice) map[string]bool {
	interfaces := make(map[string]bool)
	add := func(name string) {
		if name != "" {
			interfaces[strings.ToLower(name)] = true
		}
	}
	for i := range devices {
		add(devices[i].NetworkInterface)
		add(interfaceNameFromScopedAddress(devices[i].IPAddress))
		for _, addr := range devices[i].Addresses {
			add(interfaceNameFromScopedAddress(addr))
		}
	}
	return interfaces
}

func interfaceNameFromScopedAddress(addr string) string {
	_, zone, ok := strings.Cut(addr, "%")
	if !ok {
		return ""
	}
	return zone
}

func ethernetInterfaceUSBSummary(iface models.EthernetInterface) string {
	label := iface.Name
	if iface.DisplayName != "" && !strings.EqualFold(iface.DisplayName, iface.Name) {
		label = fmt.Sprintf("%s (%s)", iface.DisplayName, iface.Name)
	}
	if iface.LinkSpeed != "" {
		return label + " " + iface.LinkSpeed
	}
	return label
}

func discoverTableItems(collection *models.DevicesCollection) []discoverTableItem {
	var items []discoverTableItem
	if collection == nil {
		return items
	}
	annotateLANUSBFromEthernet(collection)

	lanInterfaces := lanDeviceInterfaces(collection.LANDevices)
	for _, d := range collection.USBDevices {
		if d.NetworkInterface != "" && lanInterfaces[strings.ToLower(d.NetworkInterface)] {
			// The board answers on its USB network link, so it already has a
			// row with an address and agent. A second row would only repeat
			// its USB product name.
			continue
		}
		deviceType := "USB"
		var selectionKey string
		if d.SerialNumber != "" {
			selectionKey = "usb-serial:" + d.VendorID + ":" + d.ProductID + ":" + d.SerialNumber
		} else if d.NetworkInterface != "" {
			selectionKey = "usb-interface:" + d.NetworkInterface
		}
		items = append(items, discoverTableItem{
			selectionKey: selectionKey,
			picker: tui.PickerItem{
				Name:          discovery.SanitiseDisplayName(d.DisplayName),
				Type:          deviceType,
				USB:           d.USBVersion,
				Address:       d.Hostname,
				AgentVersion:  discovery.SanitiseDisplayName(d.AgentVersion),
				AgentOutdated: agentBehindCLI(version.Version, d.AgentVersion),
				DedupKey:      d.DisplayName,
				SortKey:       deviceSortKey(d.DisplayName, d.USBVersion),
			},
			info: discoverDeviceInfo{
				Name:    d.DisplayName,
				Type:    deviceType,
				USB:     d.USBVersion,
				Address: d.Hostname,
				Version: d.AgentVersion,
			},
		})
	}
	for _, d := range collection.MergedDevices() {
		deviceType := d.ConnectionTypes()
		usb := ""
		if d.LAN != nil {
			usb = d.LAN.USB
		}
		address := d.Address()
		var lanKey, lanPinKey string
		if d.LAN != nil {
			lanKey = discoverycache.Key(d.LAN.ID, d.LAN.DisplayName)
			lanPinKey = pinKeyForLANDevice(d.LAN)
			address = preferredLANAddress(*d.LAN)
		}
		hint := lanProbeHint(d.LAN)
		key := d.DisplayName
		if d.Mesh != nil {
			key = d.Mesh.Principal
			if d.LAN == nil {
				hint = meshPathHint(d.Mesh)
			}
		}
		provisioned := lanProvisionedDisplay(d.LAN)
		var failure *models.ProbeFailure
		probe := tui.ProbeNone
		if d.LAN != nil {
			failure = d.LAN.ProbeFailure
		}
		if failure != nil {
			probe = tui.ProbeFailed
		}
		items = append(items, discoverTableItem{
			selectionKey: discoverMergedSelectionKey(d, lanKey),
			picker: tui.PickerItem{
				Name:          discovery.SanitiseDisplayName(d.DisplayName),
				Type:          deviceType,
				USB:           usb,
				Address:       address,
				AgentVersion:  discovery.SanitiseDisplayName(d.AgentVersion),
				AgentOutdated: agentBehindCLI(version.Version, d.AgentVersion),
				OS:            d.DisplayOS(),
				OSVersion:     d.OSVersion,
				Provisioned:   provisioned,
				Hint:          hint,
				Probe:         probe,
				DedupKey:      key,
				SortKey:       deviceSortKey(d.DisplayName, usb),
			},
			info: discoverDeviceInfo{
				Name:         d.DisplayName,
				Mesh:         d.Mesh,
				Type:         deviceType,
				USB:          usb,
				Address:      address,
				Version:      d.AgentVersion,
				Provisioned:  provisioned,
				ProbeFailure: failure,
			},
			lanKey:    lanKey,
			lanPinKey: lanPinKey,
		})
	}
	for _, d := range collection.Simulators {
		// The one-shot table has no Simulator tab, so the type column is what
		// tells a VM apart from a device on the network.
		const deviceType = "Simulator"
		address := preferredLANAddress(d)
		items = append(items, discoverTableItem{
			selectionKey: "simulator:" + d.ID,
			picker: tui.PickerItem{
				Name:          discovery.SanitiseDisplayName(d.DisplayName),
				Type:          deviceType,
				Address:       address,
				AgentVersion:  discovery.SanitiseDisplayName(d.AgentVersion),
				AgentOutdated: agentBehindCLI(version.Version, d.AgentVersion),
				OS:            d.OS,
				OSVersion:     d.OSVersion,
				DedupKey:      d.ID,
				SortKey:       deviceSortKey(d.DisplayName, ""),
			},
			info: discoverDeviceInfo{
				Name:    d.DisplayName,
				Type:    deviceType,
				Address: address,
				Version: d.AgentVersion,
			},
		})
	}
	for _, d := range collection.ExternalDevices {
		// Wendy Lite devices are merged with BLE Lite in MergedDevices().
		if d.ProviderKey == "wendy-lite" {
			continue
		}
		addr := externalProviderAddress(d.ProviderKey, d.ID)
		deviceType := externalProviderDisplayName(d.ProviderKey)
		items = append(items, discoverTableItem{
			selectionKey: "provider:" + d.ProviderKey + ":" + d.ID,
			picker: tui.PickerItem{
				Name:    discovery.SanitiseDisplayName(d.DisplayName),
				Type:    deviceType,
				Address: addr,
				// Not AgentOutdated: a provider reports its own runtime version
				// (e.g. Docker's), which is not comparable to the CLI's.
				AgentVersion: discovery.SanitiseDisplayName(d.AgentVersion),
				OS:           d.OS,
				OSVersion:    d.OSVersion,
				DedupKey:     d.DisplayName,
				SortKey:      externalProviderSortKey(d.ProviderKey, d.DisplayName),
			},
			info: discoverDeviceInfo{
				Name:    d.DisplayName,
				Type:    deviceType,
				Address: addr,
				Version: d.AgentVersion,
			},
		})
	}

	sort.SliceStable(items, func(i, j int) bool {
		return discoverSortKey(items[i].picker) < discoverSortKey(items[j].picker)
	})

	return items
}

func discoverMergedSelectionKey(device models.DiscoveredDevice, lanKey string) string {
	switch {
	case lanKey != "":
		return "lan:" + lanKey
	case len(device.Externals) > 0:
		// Merged provider rows are Wendy Lite boards. Use the same identity
		// that groups their USB, LAN and BLE sightings.
		external := device.Externals[0]
		if id := external.LiteDedupID(); id != "" {
			return "lite:" + id
		}
		return "lite-connection:" + external.ID
	case device.Mesh != nil:
		return "mesh:" + device.Mesh.Principal
	case device.Bluetooth != nil:
		if id := firstNonEmpty(device.Bluetooth.ID, device.Bluetooth.Address); id != "" {
			return "ble:" + id
		}
	}
	return ""
}

func discoverPickerItems(items []discoverTableItem) []tui.PickerItem {
	pickerItems := make([]tui.PickerItem, 0, len(items))
	for _, item := range items {
		pickerItems = append(pickerItems, item.picker)
	}
	return pickerItems
}

func discoverSortKey(item tui.PickerItem) string {
	if item.SortKey != "" {
		return item.SortKey
	}
	key := item.DedupKey
	if key == "" {
		key = item.Name
	}
	return strings.ToLower(key)
}

func externalProviderDisplayName(key string) string {
	for _, provider := range providers.AllProviders() {
		if provider.Key() == key {
			return provider.DisplayName()
		}
	}
	return key
}

func externalProviderSortKey(providerKey, name string) string {
	switch providerKey {
	case providers.ProviderKeyAppleContainer:
		return "~0_apple_container_" + strings.ToLower(name)
	case providers.ProviderKeyDocker:
		return "~0_docker_" + strings.ToLower(name)
	case providers.ProviderKeyLocal:
		return "~1_" + strings.ToLower(name)
	}
	return ""
}

// externalProviderAddress returns the provider-qualified ID shown in the
// Address column. Local runtime providers have fixed, meaningless IDs, so
// their address is hidden.
func externalProviderAddress(providerKey, id string) string {
	switch providerKey {
	case providers.ProviderKeyAppleContainer, providers.ProviderKeyDocker, providers.ProviderKeyLocal:
		return ""
	}
	return fmt.Sprintf("%s: %s", providerKey, id)
}

func externalProviderPickerHint(providerKey string) string {
	switch providerKey {
	case providers.ProviderKeyAppleContainer:
		return "Hint: Use Apple Container for local Dockerfile/Containerfile runs on Apple silicon Macs. Compose projects still require Docker."
	case providers.ProviderKeyDocker:
		return "Hint: Use Docker for local container or Compose runs when you do not need WendyOS hardware."
	case providers.ProviderKeyLocal:
		return fmt.Sprintf("Hint: Use %s for native Swift, Go, or Python apps that should run directly on this computer.", providers.LocalDisplayName())
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// copyDeviceJSON marshals v as indented JSON, copies it to the clipboard,
func copyDeviceJSON(v interface{}) (message string, isError bool) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf("Copy failed: %v", err), true
	}
	if err := clipboardWriter(string(data)); err != nil {
		return fmt.Sprintf("Copy failed: %v", err), true
	}
	return "Copied device info as JSON to clipboard.", false
}

func clearFlashAfter(d time.Duration) tea.Cmd {
	return func() tea.Msg {
		time.Sleep(d)
		return flashClearMsg{}
	}
}

// clipboardWriter is the function used to copy text to the clipboard.
// It is a package-level variable so tests can replace it.
var clipboardWriter = copyToClipboard

// clipboardCandidate describes a clipboard tool and its arguments.
type clipboardCandidate struct {
	name string
	args []string
}

// execLookPath and execCommand are package-level variables so tests can stub them.
var execLookPath = exec.LookPath
var execCommand = exec.Command

func shouldCaptureClipboardStderr(goos string) bool {
	// wl-copy, xclip, and xsel commonly fork into the background to keep owning
	// the clipboard selection. If os/exec captures stderr through a pipe, the
	// daemonized child can inherit that pipe and Cmd.Wait can block indefinitely.
	return goos != "linux"
}

func runClipboardCommand(cmd *exec.Cmd, timeout time.Duration) error {
	cmd.WaitDelay = 500 * time.Millisecond
	if err := cmd.Start(); err != nil {
		return err
	}

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case err := <-done:
		return err
	case <-timer.C:
		// Non-blocking check: if the command completed at the same moment the
		// timer fired (select race), return the real exit status instead of a
		// spurious timeout error.
		select {
		case err := <-done:
			return err
		default:
		}
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		select {
		case <-done:
		case <-time.After(cmd.WaitDelay + 100*time.Millisecond):
		}
		return fmt.Errorf("timed out after %s", timeout)
	}
}

// clipboardCommandTimeout bounds clipboard helper execution. Some Linux clipboard
// tools daemonize to own the selection; if they (or their child processes) keep
// inherited file descriptors open, waiting on the command can otherwise hang the
// interactive discover TUI.
var clipboardCommandTimeout = 2 * time.Second

func copyToClipboard(text string) error {
	var candidates []clipboardCandidate
	switch runtime.GOOS {
	case "darwin":
		candidates = []clipboardCandidate{
			{name: "pbcopy"},
		}
	case "linux":
		candidates = []clipboardCandidate{
			{name: "wl-copy"},
			{name: "xclip", args: []string{"-selection", "clipboard"}},
			{name: "xsel", args: []string{"--clipboard", "--input"}},
		}
	case "windows":
		candidates = []clipboardCandidate{
			{name: "clip.exe"},
		}
	default:
		return fmt.Errorf("clipboard not supported on %s; copy the output manually", runtime.GOOS)
	}
	var errs []string
	for _, c := range candidates {
		if _, err := execLookPath(c.name); err != nil {
			continue
		}
		var stderr bytes.Buffer
		cmd := execCommand(c.name, c.args...)
		cmd.Stdin = strings.NewReader(text)
		if shouldCaptureClipboardStderr(runtime.GOOS) {
			cmd.Stderr = &stderr
		}
		if err := runClipboardCommand(cmd, clipboardCommandTimeout); err != nil {
			detail := stderr.String()
			if detail == "" {
				detail = err.Error()
			}
			errs = append(errs, fmt.Sprintf("%s: %s", c.name, strings.TrimSpace(detail)))
			continue
		}
		return nil
	}
	if len(errs) > 0 {
		return fmt.Errorf("all clipboard tools failed: %s", strings.Join(errs, "; "))
	}
	names := make([]string, len(candidates))
	for i, c := range candidates {
		names[i] = c.name
	}
	return fmt.Errorf("no clipboard tool found; install one of: %s", strings.Join(names, ", "))
}

// errCreateSimulator asks the discover loop to create a VM and come back. Not a
// sentinel: the name travels with it, and the TUI has to be gone before the
// download starts so its progress program can own the terminal.
type errCreateSimulator struct{ name string }

func (e *errCreateSimulator) Error() string { return "create simulator " + e.name }

// errStartSimulator asks the discover loop to start a VM and come back, for the
// same reason as errCreateSimulator: the boot owns the terminal while it runs.
type errStartSimulator struct{ name string }

func (e *errStartSimulator) Error() string { return "start simulator " + e.name }
