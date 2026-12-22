package providers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/espidftoolchain"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/swifttoolchain"
	"github.com/wendylabsinc/wendy/go/litebuild"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
)

const (
	// microWendyServiceType is the mDNS service type advertised by ESP32 Wendy devices.
	microWendyServiceType = discovery.WendyLiteServiceType

	// Currently supported SDK for WASI on Wendy Lite.
	// This also works for older projects that expected to build for wasm32-unknown-none-wasm
	microWendyEmbeddedSDK = "-embedded"
	microWendySwiftTarget = "wasm32-unknown-wasip1"
)

// microWendyBuildContext is stored in BuiltApp.Context.
type microWendyBuildContext struct {
	AppPath string
	AppType liteclient.AppType
}

// MicroWendyProvider builds Swift packages to WASM and serves them to ESP32 devices.
type MicroWendyProvider struct{}

func (p *MicroWendyProvider) Key() string         { return "wendy-lite" }
func (p *MicroWendyProvider) DisplayName() string { return "Wendy Lite" }

func (p *MicroWendyProvider) IsAvailable(ctx context.Context) bool {
	return true
}

func (p *MicroWendyProvider) CheckRequirements(ctx context.Context) error {
	return nil
}

// FindSelectedLiteUSB resolves an explicit tty or COM selector without
// waiting for unrelated boards, LAN services or other providers.
func FindSelectedLiteUSB(ctx context.Context, selector string) (*models.ExternalDevice, bool) {
	port, ok := strings.CutPrefix(selector, "wendy-lite:")
	if !ok {
		return nil, false
	}
	if !strings.HasPrefix(port, "/dev/") {
		number, com := strings.CutPrefix(port, "COM")
		if _, err := strconv.ParseUint(number, 10, 32); runtime.GOOS != "windows" || !com || err != nil {
			return nil, false
		}
	}
	scan, cancel := context.WithTimeout(ctx, discovery.LiteSerialIdleTimeout)
	defer cancel()
	device, found := discovery.FindSerialDevice(scan, port)
	if !found {
		return nil, true
	}
	row := (&MicroWendyProvider{}).serialExternalDevice(device)
	return &row, true
}

// DiscoverLiteUSB lists only physical WendyCom boards, including a busy
// candidate when its USB session is reserved by another invocation.
func DiscoverLiteUSB(ctx context.Context, sd *discovery.SerialDiscovery) []models.ExternalDevice {
	sd.StartScan(0)
	scan, stop := context.WithTimeout(ctx, discovery.LiteSerialIdleTimeout)
	defer stop()
	var rows []models.ExternalDevice
	p := MicroWendyProvider{}
	for _, dev := range sd.WaitForIdle(scan) {
		rows = append(rows, p.serialExternalDevice(dev))
	}
	return rows
}

// DiscoverDevices finds Wendy Lite boards plugged in over USB serial and
// reachable on the LAN via mDNS.
//
// Bluetooth boards cannot be discovered through this method — use
// DiscoverDevicesContinuous instead. A BLE scan has no end of its own (see
// DeviceProvider.DiscoverDevices), and every candidate then needs a
// connect-and-read of its info service on a radio that can take seconds just
// to come up (see startBLELiteSource), so folding it in would stretch this
// one-shot call far past the wait a caller expects here.
func (p *MicroWendyProvider) DiscoverDevices(ctx context.Context) ([]models.ExternalDevice, error) {
	return discovery.DiscoverLite(ctx)
}

func (p *MicroWendyProvider) mdnsExternalDevice(svc discovery.MDNSService) models.ExternalDevice {
	return discovery.LiteMDNSDevice(svc)
}

func (p *MicroWendyProvider) serialExternalDevice(dev discovery.SerialDevice) models.ExternalDevice {
	return discovery.LiteSerialDevice(dev)
}

func (p *MicroWendyProvider) bleExternalDevice(dev discovery.BLELiteDevice) models.ExternalDevice {
	return liteconnect.BLEDevice(dev)
}

// DiscoverDevicesContinuous streams wendy-lite devices as they are found:
// mDNS services via continuous browsing, serial devices via the background
// serial scanner, and Wendy Lite boards over BLE. Continuous mDNS browsing
// works on every platform — macOS via mDNSResponder, Linux via Avahi over
// D-Bus (hashicorp/mdns when the daemon is unreachable), Windows via
// hashicorp/mdns — so the polling fallback in callers is now only reached if
// the browse itself fails to start.
//
// BLE reaches a board that is neither plugged in nor on the network, which is
// the case the other two sources cannot cover at all — and the case
// DiscoverDevices cannot serve.
//
// Each emission is the whole set discovered so far across the three sources,
// per the ContinuousDiscoverer contract; see streamDevices for how they merge.
func (p *MicroWendyProvider) DiscoverDevicesContinuous(ctx context.Context) (<-chan []models.ExternalDevice, error) {
	svcCh, err := discovery.BrowseMDNSServicesContinuous(ctx, microWendyServiceType)
	if err != nil {
		return nil, err
	}

	bleCh := startBLELiteSource(ctx)

	sd := discovery.NewSerialDiscovery()
	sd.StartScan(3 * time.Second)

	// Coalesce serial snapshots into a capacity-1 channel: the listener must
	// never block (it runs under SerialDiscovery's notify lock), and only the
	// latest snapshot matters. notify() serializes listener calls, so the
	// drain-then-send below never races with itself.
	serialUpdates := make(chan []discovery.SerialDevice, 1)
	listenerID := sd.AddListener(func(devices []discovery.SerialDevice) {
		select {
		case serialUpdates <- devices:
		default:
			select {
			case <-serialUpdates:
			default:
			}
			serialUpdates <- devices
		}
	})

	ch := make(chan []models.ExternalDevice, 16)
	go func() {
		defer close(ch)
		defer sd.RemoveListener(listenerID)
		defer sd.StopScan()
		p.streamDevices(ctx, svcCh, serialUpdates, bleCh, sd.Devices(), ch)
	}()

	return ch, nil
}

// startBLELiteSource forwards the BLE discovery stream, started off the
// caller's goroutine: bringing up the radio waits several seconds for the
// adapter when Bluetooth is switched off, and the mDNS and serial rows must
// not queue behind that.
//
// BLE is best-effort — no radio, no Bluetooth permission, or no GATT client on
// this platform is ordinary — so a failure to start is not reported: the
// channel simply closes, which streamDevices reads as "no BLE source".
func startBLELiteSource(ctx context.Context) <-chan []discovery.BLELiteDevice {
	out := make(chan []discovery.BLELiteDevice)
	go func() {
		defer close(out)
		devices, err := discovery.BLELiteDeviceDiscoverContinuous(ctx)
		if err != nil {
			return
		}
		for snapshot := range devices {
			select {
			case out <- snapshot:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

// streamDevices merges the three discovery sources onto out until ctx is
// done. known is the serial backlog — the devices the scanner had already
// found before the listener was registered.
//
// A source dying — the mDNS browse channel or the BLE channel closing — is
// not a reason to stop: each drops out and the merge keeps running on
// whatever's left, since neither consumer has a way to recover BLE coverage
// on its own (see startBLELiteSource and DiscoverDevicesContinuous). Only
// ctx.Done() ends the stream.
//
// Each source's latest view is kept here and every emission carries the union
// of all three, as ContinuousDiscoverer requires. The sources report shapes
// that differ, and the merge mirrors each one: serial and BLE deliver whole
// sets, so the newest set replaces the previous and a board that stopped being
// reported drops out; the mDNS browse only announces arrivals, so its rows
// accumulate (re-announcements update in place rather than duplicating) until
// the browse itself ends, after which they simply stay as last reported.
//
// Split out from DiscoverDevicesContinuous so the merge can be exercised with
// plain channels: the real sources browse the network and open serial ports.
func (p *MicroWendyProvider) streamDevices(
	ctx context.Context,
	svcCh <-chan discovery.MDNSService,
	serialUpdates <-chan []discovery.SerialDevice,
	bleCh <-chan []discovery.BLELiteDevice,
	known []discovery.SerialDevice,
	out chan<- []models.ExternalDevice,
) {
	var mdns, serial, ble []models.ExternalDevice

	upsertMDNS := func(dev models.ExternalDevice) {
		for i := range mdns {
			if mdns[i].ID == dev.ID {
				mdns[i] = dev
				return
			}
		}
		mdns = append(mdns, dev)
	}

	serialDevices := func(snap []discovery.SerialDevice) []models.ExternalDevice {
		devices := make([]models.ExternalDevice, 0, len(snap))
		for _, dev := range snap {
			devices = append(devices, p.serialExternalDevice(dev))
		}
		return devices
	}

	// emit builds a fresh slice every time rather than handing out the
	// per-source ones: the consumer keeps a snapshot (and pointers into it)
	// past the next update, so the two must not share backing arrays. An empty
	// union is not sent — there is nothing to report yet, and the seeding call
	// below would otherwise emit one for an empty backlog.
	emit := func() bool {
		if len(mdns)+len(serial)+len(ble) == 0 {
			return true
		}
		snapshot := make([]models.ExternalDevice, 0, len(mdns)+len(serial)+len(ble))
		snapshot = append(snapshot, mdns...)
		snapshot = append(snapshot, serial...)
		snapshot = append(snapshot, ble...)
		select {
		case out <- snapshot:
			return true
		case <-ctx.Done():
			return false
		}
	}

	serial = serialDevices(known)
	if !emit() {
		return
	}

	for {
		select {
		case svc, ok := <-svcCh:
			if !ok {
				// The mDNS browse ending (typically a backend error — see
				// discovery.BrowseMDNSServicesContinuous) is not a reason to
				// stop, mirroring the BLE case below: drop the source and
				// keep the other two running. The rows already found stay in
				// the snapshot; new arrivals just stop.
				svcCh = nil
				continue
			}
			if !discovery.ConnectableLiteService(svc) {
				continue
			}
			upsertMDNS(p.mdnsExternalDevice(svc))
		case snap := <-serialUpdates:
			serial = serialDevices(snap)
		case snap, ok := <-bleCh:
			if !ok {
				// Unlike the mDNS browse, a BLE stream that ends is not a
				// reason to stop: drop the source and keep the other two
				// running. Nothing to tear down — the scan stops with ctx.
				// The rows it already found stay in the snapshot; the source
				// going away is not evidence the boards did.
				bleCh = nil
				continue
			}
			ble = make([]models.ExternalDevice, 0, len(snap))
			for _, dev := range snap {
				if dev.Info.MTLSEnabled {
					ble = append(ble, p.bleExternalDevice(dev))
				}
			}
		case <-ctx.Done():
			return
		}

		// Reached only when a source actually changed: the continue paths
		// above (an unusable mDNS record, the mDNS browse closing, the BLE
		// source closing) skip it.
		if !emit() {
			return
		}
	}
}

func (p *MicroWendyProvider) SupportedBuildTypes() []string {
	return []string{"swift", "esp-idf"}
}

func (p *MicroWendyProvider) CanBuild(projectPath string) bool {
	_, err := os.Stat(filepath.Join(projectPath, "Package.swift"))
	return err == nil
}

func (p *MicroWendyProvider) Build(ctx context.Context, device models.ExternalDevice, projectPath, projectType, product string, debug bool) (*BuiltApp, error) {
	switch projectType {
	case "swift":
		return p.buildSwift(ctx, device, projectPath, product, debug)
	case "esp-idf":
		return p.buildEspIdf(ctx, device, projectPath, product)
	default:
		return nil, fmt.Errorf("wendy-lite provider: unsupported project type %q", projectType)
	}
}

// buildSwift compiles a Swift package to WASM for the embedded WASI target.
func (p *MicroWendyProvider) buildSwift(ctx context.Context, device models.ExternalDevice, projectPath, product string, debug bool) (*BuiltApp, error) {
	// get device info
	di, err := p.GetDeviceInfo(ctx, device)
	if err != nil {
		return nil, fmt.Errorf("getting device info: %w", err)
	}

	// check device capability
	if !di.WasmAppSupport {
		return nil, &AppRequirementsUnsupportedError{Device: device, Missing: "WASM apps", Target: di.DeviceType}
	}

	swiftlyTestCmd := exec.CommandContext(ctx, "swiftly", "--version")
	if swiftlyTestCmd.Run() != nil {
		return nil, fmt.Errorf("swiftly is not installed or not in PATH")
	}

	if err := swifttoolchain.EnsureSwiftVersion(ctx, os.Stdout, os.Stderr); err != nil {
		return nil, err
	}

	sdk, err := swifttoolchain.FindSwiftSDK(ctx, "wasm32", os.Stdout, os.Stderr)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(sdk, microWendyEmbeddedSDK) {
		sdk += microWendyEmbeddedSDK
	}

	args := []string{"build", "--swift-sdk", sdk, "--triple", microWendySwiftTarget}
	if !debug {
		args = append(args, "-c", "release")
	}
	cmd := swifttoolchain.SwiftCommandContext(ctx, args...)
	cmd.Dir = projectPath
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("swift build (wasi): %w", err)
	}

	binArgs := []string{
		"build",
		"--swift-sdk", sdk,
		"--triple", microWendySwiftTarget,
		"--product", product,
		"--show-bin-path",
	}
	if !debug {
		binArgs = append(binArgs, "-c", "release")
	}
	binCmd := swifttoolchain.SwiftCommandContext(ctx, binArgs...)
	binCmd.Dir = projectPath
	binCmd.Stderr = os.Stderr
	out, err := binCmd.Output()
	if err != nil {
		return nil, fmt.Errorf("swift build --show-bin-path: %w", err)
	}

	binDir := strings.TrimSpace(string(out))
	if binDir == "" {
		return nil, fmt.Errorf("swift build --show-bin-path returned an empty path for %s", product)
	}

	wasmPath := filepath.Join(binDir, product+".wasm")
	if _, err := os.Stat(wasmPath); err != nil {
		return nil, fmt.Errorf("expected WASM output at %s: %w", wasmPath, err)
	}

	return &BuiltApp{
		ProviderKey: p.Key(),
		Device:      device,
		AppName:     product,
		Context:     &microWendyBuildContext{AppPath: wasmPath, AppType: liteclient.AppTypeWasm},
	}, nil
}

// espIdfBinaryPath returns the path of the firmware binary an ESP-IDF build
// produces in projectPath's build folder. The binary is named after the CMake
// project() name, falling back to product when no project() declaration is
// found. It returns an error if the binary does not exist.
func espIdfBinaryPath(projectPath, product string) (string, error) {
	binName := espidftoolchain.ProjectName(projectPath)
	if binName == "" {
		binName = product
	}
	binPath := filepath.Join(projectPath, "build", binName+".bin")
	if _, err := os.Stat(binPath); err != nil {
		return "", fmt.Errorf("expected ESP-IDF app binary at %s: %w", binPath, err)
	}
	return binPath, nil
}

// AppRequirementsUnsupportedError identifies unsupported firmware capabilities.
type AppRequirementsUnsupportedError = liteconnect.AppRequirementsUnsupportedError

// MissingWendyCoreError lets the CLI offer to configure an ESP-IDF project.
// Toolchain is the one that configured the project, so setup uses it too.
// Version is the Wendy Lite version of the device, which the added
// dependency is pinned to ("" when unknown).
type MissingWendyCoreError struct {
	Toolchain *espidftoolchain.ProjectToolchain
	Version   string
}

func (*MissingWendyCoreError) Error() string {
	return "this project does not include the wendy_core component; run 'wendy run' interactively to add it, or add it to main/idf_component.yml and call ESP_ERROR_CHECK(wendy_core_init()) first in app_main()"
}

// LiteAppDefaultsError reports that the project's sdkconfig.defaults.wendy
// (litebuild.AppDefaultsFile) is missing, or is for another Wendy Lite
// version or build profile than the device. The CLI offers to write it.
type LiteAppDefaultsError struct {
	Status        litebuild.AppDefaultsStatus
	Version       string // the Wendy Lite version of the device
	Profile       string // the build profile of the device
	BoardMismatch bool   // matching version and profile, stale board metadata
	Target        string // the chip of the device
}

func (e *LiteAppDefaultsError) Error() string {
	if e.BoardMismatch {
		return fmt.Sprintf("%s does not match the device board. Run 'wendy run' interactively to update it", litebuild.AppDefaultsFile)
	}
	if e.Status.State == litebuild.AppDefaultsMissing {
		return fmt.Sprintf("this project has no %s, the configuration of the Wendy Lite build on the device; run 'wendy run' interactively to create it", litebuild.AppDefaultsFile)
	}
	return fmt.Sprintf("%s is not for the Wendy Lite version and build profile of the device (Wendy Lite %s); run 'wendy run' interactively to update it", litebuild.AppDefaultsFile, litebuild.ShortVersion(e.Version))
}

// MissingSdkconfigDefaultsListError reports that the project CMakeLists.txt
// does not set espidftoolchain.SdkconfigDefaultsLine, or that a file of the
// list is missing. The CLI offers to fix it.
type MissingSdkconfigDefaultsListError struct{}

func (*MissingSdkconfigDefaultsListError) Error() string {
	return fmt.Sprintf("the project must use %s first in SDKCONFIG_DEFAULTS, before the project.cmake include; run 'wendy run' interactively to set this up while preserving the project defaults", litebuild.AppDefaultsFile)
}

// WendyCoreVersionError reports that the wendy_core dependency of
// main/idf_component.yml is not pinned to the Wendy Lite version of the
// device. The CLI offers to change it.
type WendyCoreVersionError struct {
	Current string // the version in the manifest, "" for none
	Version string // the Wendy Lite version of the device
}

func (e *WendyCoreVersionError) Error() string {
	return fmt.Sprintf("main/idf_component.yml uses %s of wendy_core, but the device runs Wendy Lite %s; set version: %q in the wendy_core dependency, or run 'wendy run' interactively to change it", WendyCoreVersionText(e.Current), litebuild.ShortVersion(e.Version), e.Version)
}

// IDFVersionChangedError reports that the build folder of the project was
// configured with another ESP-IDF version than the one of the Wendy Lite
// build of the device: idf.py refuses it, as each ESP-IDF version has its
// own Python environment. The CLI offers to clean it with idf.py fullclean,
// run through Toolchain.
type IDFVersionChangedError struct {
	Configured string // the ESP-IDF of the build folder, such as "v6.0.3"
	Version    string // the ESP-IDF of the build, such as "v6.1"
	Toolchain  *espidftoolchain.ProjectToolchain
}

func (e *IDFVersionChangedError) Error() string {
	return fmt.Sprintf("the build folder was configured with ESP-IDF %s, but the Wendy Lite build of the device uses ESP-IDF %s; run 'idf.py fullclean', or run 'wendy run' interactively to clean it", e.Configured, e.Version)
}

// IDFPythonChangedError reports that the active EIM interpreter path differs
// from the path saved in the native app build folder.
type IDFPythonChangedError struct {
	Toolchain *espidftoolchain.ProjectToolchain
}

func (e *IDFPythonChangedError) Error() string {
	return "the ESP-IDF Python interpreter path changed. Run 'wendy run' interactively or with '--yes' to clean the build folder"
}

// WendyCoreVersionText describes the version of a wendy_core dependency:
// "" is the default branch.
func WendyCoreVersionText(version string) string {
	if version == "" {
		return "the default branch"
	}
	return "version " + litebuild.ShortVersion(version)
}

// buildEspIdf builds an ESP-IDF project with idf.py (via eim) and picks up
// the firmware binary from the project's build folder. The binary is named
// after the CMake project() name, which may differ from the app ID.
func (p *MicroWendyProvider) buildEspIdf(ctx context.Context, device models.ExternalDevice, projectPath, product string) (*BuiltApp, error) {
	// get device info
	di, err := p.getDeviceInfo(ctx, device, true)
	if err != nil {
		return nil, fmt.Errorf("getting device info: %w", err)
	}

	// check device capability
	if !di.NativeAppSupport {
		return nil, &AppRequirementsUnsupportedError{Device: device, Missing: "native apps", Target: di.DeviceType}
	}
	// A native app is built for the Wendy Lite version and build profile of
	// the device.
	if di.LiteVersion == "" {
		return nil, errors.New("the device does not report its Wendy Lite version; it probably runs an old or custom version of Wendy Lite; use the command 'wendy install' to reinstall the board")
	}

	target := di.DeviceType
	if strings.ContainsAny(target, " \t\r\n") {
		return nil, fmt.Errorf("invalid device target %q", target)
	}
	toolchain, err := espidftoolchain.LoadProjectToolchain(projectPath, target)
	if err != nil {
		return nil, err
	}
	eim := toolchain.Image == ""
	// EIM installs ESP-IDF, so it comes first. The ESP-IDF version comes
	// from the build profile, below.
	if eim {
		if err := espidftoolchain.CheckEIM(ctx); err != nil {
			return nil, err
		}
	}

	// Set up the project for the Wendy Lite build of the device. Each
	// check gives an error that the CLI offers to fix before it builds
	// again.
	if err := checkLiteProjectSetup(projectPath, di, target); err != nil {
		return nil, err
	}
	// A defaults file only fills the options that sdkconfig does not have
	// yet: sdkconfig is generated again when its defaults change.
	regenerate := espidftoolchain.SdkconfigStale(projectPath, litebuild.AppDefaultsFile, "CMakeLists.txt")
	// The ESP-IDF of the Wendy Lite build of the device. A container
	// toolchain keeps the ESP-IDF of its image.
	if eim {
		if err := useLiteIDF(ctx, toolchain, di, target); err != nil {
			return nil, err
		}
	}
	if err := toolchain.Ensure(ctx); err != nil {
		return nil, err
	}
	if err := checkNativeAppBuildCache(ctx, projectPath, toolchain); err != nil {
		return nil, err
	}

	configuredTarget := espidftoolchain.ProjectTarget(projectPath)
	if target != "" && (target != configuredTarget || regenerate) {
		if err := toolchain.Run(ctx, projectPath, "set-target", target); err != nil {
			return nil, fmt.Errorf("idf.py set-target %s: %w", target, err)
		}
	}

	// verify the configuration
	sdkconfig, err := espidftoolchain.ReadSdkconfig(projectPath, []string{
		"CONFIG_WENDY_CORE",
		"CONFIG_WENDY_USJ",
		"CONFIG_ESP_CONSOLE_USB_SERIAL_JTAG_ENABLED",
	})
	if err != nil {
		return nil, fmt.Errorf("reading sdkconfig: %w", err)
	}
	if sdkconfig["CONFIG_WENDY_USJ"] == true && sdkconfig["CONFIG_ESP_CONSOLE_USB_SERIAL_JTAG_ENABLED"] == true {
		return nil, errors.New("Wendy Lite owns the USB Serial/JTAG controller, so the console must not be routed to it — set CONFIG_ESP_CONSOLE_UART_DEFAULT=y and CONFIG_ESP_CONSOLE_SECONDARY_NONE=y in sdkconfig")
	}
	if sdkconfig["CONFIG_WENDY_CORE"] != true {
		// Some wendy_core versions do not declare CONFIG_WENDY_CORE. The
		// configured component list still records whether they are linked.
		hasCore, err := espidftoolchain.HasBuildComponent(projectPath, "wendy_core")
		if err != nil {
			return nil, err
		}
		if !hasCore {
			return nil, &MissingWendyCoreError{Toolchain: toolchain, Version: di.LiteVersion}
		}
	}

	// build the project
	// Build only the app binary, not the whole firmware image.
	if err := toolchain.Run(ctx, projectPath, "gen_project_binary"); err != nil {
		return nil, fmt.Errorf("build: idf.py gen_project_binary: %w", err)
	}

	// verify the presence of the output bin file
	binPath, err := espIdfBinaryPath(projectPath, product)
	if err != nil {
		return nil, err
	}

	return &BuiltApp{
		ProviderKey: p.Key(),
		Device:      device,
		AppName:     product,
		Context:     &microWendyBuildContext{AppPath: binPath, AppType: liteclient.AppTypeNative},
	}, nil
}

func checkNativeAppBuildCache(ctx context.Context, projectPath string, toolchain *espidftoolchain.ProjectToolchain) error {
	if toolchain.Image != "" {
		return nil
	}
	version := toolchain.IDFVersion()
	if configured := espidftoolchain.BuildIDFVersion(projectPath); configured != "" && !espidftoolchain.SameIDFVersion(configured, version) {
		return &IDFVersionChangedError{Configured: configured, Version: version, Toolchain: toolchain}
	}
	cachedPython, err := espidftoolchain.CachedBuildPython(projectPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	changed, err := espidftoolchain.EIMBuildPythonChanged(ctx, version, cachedPython)
	if changed {
		return &IDFPythonChangedError{Toolchain: toolchain}
	}
	return err
}

// checkLiteProjectSetup checks, in this order, that the ESP-IDF project in
// projectPath is set up for the Wendy Lite build of the device:
//
//  1. its sdkconfig.defaults.wendy is for the version and build profile of
//     the device (LiteAppDefaultsError);
//  2. its CMakeLists.txt lists that file in SDKCONFIG_DEFAULTS
//     (MissingSdkconfigDefaultsListError);
//  3. its wendy_core dependency has the version of the device
//     (WendyCoreVersionError).
func checkLiteProjectSetup(projectPath string, di *ProviderDeviceInfo, target string) error {
	status, err := litebuild.CheckAppDefaults(projectPath, di.LiteVersion, di.LiteBuildProfile)
	if err != nil {
		return err
	}
	// Older CLIs wrote the matching version and profile without board metadata.
	// A device that cannot report a board still uses the old freshness check.
	boardMismatch := status.State == litebuild.AppDefaultsOK && di.Board != "" && status.Board != di.Board
	if boardMismatch {
		status.State = litebuild.AppDefaultsOutdated
	}
	if status.State != litebuild.AppDefaultsOK {
		return &LiteAppDefaultsError{BoardMismatch: boardMismatch, Status: status, Version: di.LiteVersion, Profile: di.LiteBuildProfile, Target: target}
	}

	defaults, err := espidftoolchain.PrepareSdkconfigDefaultsList(projectPath)
	if err != nil {
		return err
	}
	if defaults != nil {
		return &MissingSdkconfigDefaultsListError{}
	}

	version, unchecked, err := espidftoolchain.PrepareWendyCoreVersion(projectPath, di.LiteVersion)
	if err != nil {
		return err
	}
	if unchecked != "" {
		fmt.Fprintln(os.Stderr, tui.Dim(unchecked+": its version is not checked."))
	}
	if version != nil {
		return &WendyCoreVersionError{Current: version.Current, Version: di.LiteVersion}
	}
	return nil
}

// useLiteIDF selects the ESP-IDF version of the Wendy Lite build of the
// device for toolchain: it solves the build profile with the master
// configuration of the device version, fetched once per process.
func useLiteIDF(ctx context.Context, toolchain *espidftoolchain.ProjectToolchain, di *ProviderDeviceInfo, target string) error {
	logf := func(format string, args ...any) { fmt.Fprintln(os.Stderr, tui.Dim(fmt.Sprintf(format, args...))) }
	model, err := litebuild.FetchMasterConf(ctx, espidftoolchain.WendyLiteGitURL, espidftoolchain.WendyLiteGitRef(di.LiteVersion), logf)
	if err != nil {
		return err
	}
	ps, err := litebuild.SolveProfile(model, di.LiteBuildProfile, target)
	if err != nil {
		return err
	}
	toolchain.UseIDF(espidftoolchain.EIMVersion(ps.IDFVersion), ps.IDFPreview)
	return nil
}

func (p *MicroWendyProvider) Run(ctx context.Context, app *BuiltApp, detach bool, output chan<- RunOutput) error {
	defer close(output)

	bc, ok := app.Context.(*microWendyBuildContext)
	if !ok {
		return fmt.Errorf("wendy-lite provider: invalid build context")
	}

	client, err := p.connectClient(ctx, app.Device)
	if err != nil {
		return err
	}
	// Closure, not a bound method: the native path below replaces client with
	// a post-reboot connection that this defer must close instead.
	defer func() { client.Close() }()

	// For WASM, PushBegin stops execution without unloading the old instance.
	// An explicit StopApp here would prevent firmware from retaining its linear
	// memory mapping when StartApp installs the replacement.

	if detach {
		if err := client.PushApp(bc.AppPath, bc.AppType, nil); err != nil {
			return fmt.Errorf("push app: %w", err)
		}
	} else {
		fmt.Println()
		pushProg := tui.NewProgress("Pushing app...")
		pp := tui.NewProgressProgram(pushProg)
		go func() {
			pushErr := client.PushApp(bc.AppPath, bc.AppType, func(written, total uint32) {
				var pct float64
				if total > 0 {
					pct = float64(written) / float64(total)
				}
				pp.Send(tui.ProgressUpdateMsg{
					Percent: pct,
					Written: int64(written),
					Total:   int64(total),
				})
			})
			pp.Send(tui.ProgressDoneMsg{Err: pushErr})
		}()
		finalModel, err := tui.RunProgram(pp)
		if err != nil {
			return fmt.Errorf("progress TUI: %w", err)
		}
		if finalModel.(tui.ProgressModel).Err() != nil {
			return fmt.Errorf("push app: %w", finalModel.(tui.ProgressModel).Err())
		}
	}

	fmt.Println()
	if bc.AppType == liteclient.AppTypeNative {
		// A native app is a full firmware image that only runs after a reboot.
		// The device drops the connection while restarting, so reconnect
		// before starting the app.
		fmt.Println("Rebooting device...")
		if err := client.ResetTargetDevice(true, 30*time.Second); err != nil {
			return fmt.Errorf("device reset: %w", err)
		}
		client.WaitReboot(ctx)
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := client.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "warning: close: %v\n", err)
		}

		fmt.Println("Waiting for device to come back...")
		select {
		case <-time.After(5 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}

		deadline := time.Now().Add(60 * time.Second)
		for {
			newClient, err := p.connectClient(ctx, app.Device)
			if err == nil {
				client = newClient
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("reconnect to device after reboot: %w", err)
			}
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}

	var consoleDetach func(abrupt bool) error
	var forwardDone chan struct{}
	if !detach {
		consoleCh, cd, err := client.ConsoleAttach(true, true)
		if err != nil {
			return fmt.Errorf("console attach: %w", err)
		}
		consoleDetach = cd

		// Console events and command responses share one ordered stream,
		// so console chunks must be drained whenever a command response is
		// outstanding — otherwise a backed-up console pipeline stalls the
		// read loop and the StartApp response below never arrives. Forward
		// from the moment of attach. The deferred receive keeps Run from
		// closing output while the forwarder may still send to it; it runs
		// after the deferred detach, which is what closes consoleCh.
		forwardDone = make(chan struct{})
		defer func() { <-forwardDone }()
		defer consoleDetach(false)
		go func() {
			defer close(forwardDone)
			for chunk := range consoleCh {
				typ := RunOutputStdout
				if chunk.Stderr {
					typ = RunOutputStderr
				}
				output <- RunOutput{Type: typ, Data: chunk.Data}
			}
		}()
	}

	fmt.Println("Starting app...")
	if err := client.StartApp(); err != nil {
		return fmt.Errorf("app start: %w", err)
	}

	output <- RunOutput{Type: RunOutputStarted}

	if forwardDone == nil {
		return nil
	}
	select {
	case <-forwardDone:
		// Device detached on its own or connection lost.
		return consoleDetach(false)
	case <-ctx.Done():
		// The run was cancelled from our side: the user hit Ctrl-C or the
		// caller gave up on the whole operation. Waiting for a detach ack
		// could hang without deadline exactly when cancellation is most
		// likely (device wedged, network gone), so send the detach without
		// waiting for the ack — giving the device a chance to stop streaming
		// right away — then close the connection so everything else fails
		// fast. If the detach never arrives, the rolling attach lease makes
		// the device stop streaming on its own.
		if err := consoleDetach(true); err != nil {
			fmt.Fprintf(os.Stderr, "warning: console detach: %v\n", err)
		}
		if err := client.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "warning: close: %v\n", err)
		}
		return nil
	}
}

func (p *MicroWendyProvider) Stop(_ context.Context, app *BuiltApp) error {
	return nil
}

func (p *MicroWendyProvider) GetDeviceInfo(ctx context.Context, device models.ExternalDevice) (*ProviderDeviceInfo, error) {
	return p.getDeviceInfo(ctx, device, false)
}

func (p *MicroWendyProvider) getDeviceInfo(ctx context.Context, device models.ExternalDevice, nativeBuild bool) (*ProviderDeviceInfo, error) {
	// An unflashed board has nothing listening on the Wendy Lite protocol, so
	// attempting to connect would only time out. Report the real reason
	// directly: this surfaces as AppRequirementsUnsupportedError, which the
	// `wendy run` install-offer flow already knows how to handle.
	if device.ConnectionInfo["needsInstall"] == "true" {
		return nil, &AppRequirementsUnsupportedError{Device: device, Missing: "Wendy Lite firmware (none installed)"}
	}
	client, err := p.connectClient(ctx, device)
	if err != nil {
		return nil, err
	}
	defer client.Close()

	di, err := client.GetDeviceInfo(3 * time.Second)
	if err != nil {
		return nil, err
	}
	info := &ProviderDeviceInfo{
		// On wendy-lite, OS version and agent version are the same.
		AgentVersion:     di.OSVersion,
		OS:               di.OS,
		OSVersion:        di.OSVersion,
		CPUArchitecture:  di.CPUArchitecture,
		DeviceType:       di.Target,
		Board:            di.Board,
		WasmAppSupport:   di.WasmAppSupport,
		NativeAppSupport: di.NativeAppSupport,
	}
	if !nativeBuild || !info.NativeAppSupport {
		return info, nil
	}
	// A firmware older than get_build_info leaves the Wendy Lite build
	// unknown; a native build then stops (buildEspIdf).
	bi, err := client.GetBuildInfo(3 * time.Second)
	switch {
	case errors.Is(err, liteclient.ErrBuildInfoUnsupported):
	case err != nil:
		return nil, fmt.Errorf("getting build info: %w", err)
	default:
		// A build with uncommitted changes is configured as its commit.
		info.LiteVersion, err = litebuild.ParseDeviceVersion(bi.OSVersion)
		if err != nil {
			return nil, err
		}
		info.LiteBuildProfile = bi.BuildProfile
	}
	return info, nil
}

func (p *MicroWendyProvider) WifiConnect(ctx context.Context, device models.ExternalDevice, ssid, password string) error {
	return p.pushWifiConf(ctx, device, &litepb.WendyConfWifi{
		Networks: []*litepb.WendyConfWifiNetwork{{Ssid: ssid, Password: password}},
	})
}

func (p *MicroWendyProvider) WifiDisconnect(ctx context.Context, device models.ExternalDevice) error {
	return p.pushWifiConf(ctx, device, &litepb.WendyConfWifi{})
}

// pushWifiConf stops the app, pushes a conf updating only the wifi root field,
// and reboots the device so the new configuration takes effect.
func (p *MicroWendyProvider) pushWifiConf(ctx context.Context, device models.ExternalDevice, wifi *litepb.WendyConfWifi) error {
	fmt.Println("Connecting to the device...")
	client, err := p.connectClient(ctx, device)
	if err != nil {
		return err
	}
	defer client.Close()

	client.StopApp() // silently ignore errors, the app may not be running

	fmt.Println("Configuring the device...")
	conf := &litepb.WendyConf{Wifi: wifi}
	if err := client.PushConf(conf, liteclient.ConfPushModeUpdate, nil); err != nil {
		return fmt.Errorf("push conf: %w", err)
	}

	fmt.Println("Rebooting the device...")
	if err := client.ResetTargetDevice(true, 0); err != nil {
		return fmt.Errorf("device reset: %w", err)
	}
	client.WaitReboot(ctx)
	return nil
}

// ConnectSensorLink opens the provider's normal authenticated connection for
// SensorLink commands. The caller must close the client.
func (p *MicroWendyProvider) ConnectSensorLink(device models.ExternalDevice) (*liteclient.WendyLiteClient, error) {
	return p.connectClient(context.Background(), device)
}

// ConnectSensorLinkContext opens a cancellable authenticated WendyCom connection.
func (p *MicroWendyProvider) ConnectSensorLinkContext(ctx context.Context, device models.ExternalDevice) (*liteclient.WendyLiteClient, error) {
	return LiteTransport.ConnectSensorLink(ctx, device)
}

// ConnectEnrollment opens only the physical USB transport for enrollment.
func (p *MicroWendyProvider) ConnectEnrollment(device models.ExternalDevice) (*liteclient.WendyLiteClient, error) {
	return p.ConnectEnrollmentContext(context.Background(), device)
}

func (p *MicroWendyProvider) ConnectEnrollmentContext(ctx context.Context, device models.ExternalDevice) (*liteclient.WendyLiteClient, error) {
	return LiteTransport.ConnectEnrollment(ctx, device)
}

func (p *MicroWendyProvider) connectClient(ctx context.Context, device models.ExternalDevice) (*liteclient.WendyLiteClient, error) {
	return LiteTransport.Connect(ctx, device)
}

// LiteTransport applies CLI-only prompting and retry reporting to the shared connector.
var LiteTransport = liteconnect.New()
