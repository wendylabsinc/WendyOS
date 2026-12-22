//go:build darwin || linux || windows

package commands

import (
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/analytics"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicename"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/serialsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/version"
	"github.com/wendylabsinc/wendy/go/internal/shared/wendyconf"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
)

type preEnrollMode int

type t234InstallOptions struct {
	DeviceType    string
	DeviceName    string
	Version       string
	Storage       string
	Artifact      *recoveryFlashpackInfo
	Force         bool
	WiFi          wifiCLIOptions
	RequestedName string
	PreEnroll     *preEnrollOptions
	Agent         *localInstallAgent
	// Nightly picks the agent seeded on /config from the same channel as the image.
	Nightly bool
}

const (
	preEnrollAuto   preEnrollMode = iota // prompt for device access in a terminal
	preEnrollForced                      // --pre-enroll explicitly set to true
	preEnrollSkip                        // open or privately owned
	preEnrollChosen                      // selected Cloud Enrolled in the access picker
)

var errESP32DeviceType = errors.New("--device-type does not support ESP32 targets; to build and flash Wendy Lite, use --device-type esp32 with --build-attr board=<board>, or the interactive picker")

func newOSInstallCmd() *cobra.Command {
	var nightly bool
	var force bool
	var noBmap bool
	var rootfsOnly bool
	var storageOverride string
	var yesOverwriteInternal bool
	var preEnroll bool
	var closeDevice bool
	var deviceType string
	var versionFlag string
	var driveFlag string
	var wifiSSID string
	var wifiPassword string
	var wifiEntries []string
	var noWifi bool
	var deviceName string
	var enrollCloudGRPC string
	var prNumber int
	var binaryPath string
	var drivers []string
	var buildAttrItems []string
	var verbose bool

	cmd := &cobra.Command{
		Use:   "install [image] [drive]",
		Short: "Install WendyOS or Wendy Lite firmware on a device",
		Long: `Interactively select a supported device, download the latest OS image or firmware, and write it to the target.

Connected devices in supported USB flashing modes are offered first.

When called with positional arguments, skips interactive prompts:
  wendy os install <image-path> <drive-id> --force

When called with manifest-backed flags, installs a specific version:
  wendy os install --device-type raspberry-pi-5 --version 0.10.4 --drive /dev/disk4 --force --no-wifi

Pre-seed multiple WiFi networks (repeatable, highest-priority first):
  wendy os install --device-type raspberry-pi-5 --drive /dev/disk4 --force \
    --wifi "ssid=Home,password=hunter2,priority=100" \
    --wifi "ssid=Office,password=corp,priority=50" \
    --wifi "ssid=Cafe,hidden=true"

Build Wendy Lite for the connected ESP32 and flash it; each --build-attr
answers one build question:
  wendy os install --device-type esp32 --build-attr board=esp32c61_devkit_c_1 --no-wifi

Flags can be provided progressively — omitted values trigger interactive pickers.
Prompts still work when output is piped, as long as you type the command in a
terminal. Without a terminal, choose first-boot Wi-Fi with --wifi, --wifi-ssid
or --no-wifi, pick the target with flags, and pass --force to skip confirmations.`,
		Args: func(cmd *cobra.Command, args []string) error {
			switch len(args) {
			case 0, 2:
				return nil
			case 1:
				return fmt.Errorf("positional arguments must be provided as [image] [drive]; got 1 argument")
			default:
				return cobra.MaximumNArgs(2)(cmd, args)
			}
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			defer startInstallSession(cmd)()
			// Alias and driver resolution can fetch manifests before runOSInstall.
			// Refuse unsupported explicit targets before either path runs.
			if isESP32Target(deviceType) {
				return errESP32DeviceType
			}
			buildAttrs, err := parseBuildAttrs(buildAttrItems)
			if err != nil {
				return err
			}
			if err := checkLiteBuildFlags(cmd, deviceType, len(args) > 0, len(buildAttrs) > 0); err != nil {
				return err
			}
			if len(drivers) > 0 {
				if len(args) != 0 || deviceType == "" || deviceName == "" {
					return usageErrorf("--driver requires --device-type and --device-name, and cannot be combined with positional image/drive arguments")
				}
				if err := validateDeviceName(deviceName); err != nil {
					return err
				}
				if os.Getenv("WENDY_AGENT_SOCKET") != "" {
					return usageErrorf("--driver must run on the host without WENDY_AGENT_SOCKET")
				}
			}
			if rootfsOnly && len(args) > 0 {
				return usageErrorf("--rootfs-only cannot be combined with positional [image] [drive] arguments")
			}
			if prNumber > 0 {
				if nightly || versionFlag != "" || len(args) > 0 {
					return usageErrorf("--pr cannot be combined with --nightly, --version, or positional image/drive arguments")
				}
				fmt.Fprintln(cmd.ErrOrStderr(), tui.WarningMessage("PR images are unhardened debug builds (passwordless root, SSH on). Do not use in production."))
			}
			// Positional direct-install mode is incompatible with manifest-backed flags.
			if len(args) > 0 && (deviceType != "" || versionFlag != "" || driveFlag != "" || wifiSSID != "" || wifiPassword != "" || len(wifiEntries) > 0 || noWifi || deviceName != "" || enrollCloudGRPC != "") {
				return usageErrorf("positional [image] [drive] arguments cannot be combined with --device-type, --version, --drive, --wifi-ssid, --wifi-password, --wifi, --no-wifi, --device-name, or --cloud-grpc")
			}
			if nightly && versionFlag != "" {
				return usageErrorf("--nightly and --version are mutually exclusive")
			}
			opts := wifiCLIOptions{
				SSID:          wifiSSID,
				Password:      wifiPassword,
				Entries:       wifiEntries,
				NoWifi:        noWifi,
				RequireChoice: true,
			}
			// Flag mistakes fail before anything is fetched, elevated or erased.
			if err := validateWiFiFlags(opts); err != nil {
				return err
			}
			if deviceName != "" {
				if err := validateDeviceName(deviceName); err != nil {
					return usageErrorf("--device-name: %w", err)
				}
			}
			// Without a terminal the installers would reach this error only after
			// elevation and drive selection; fail before them.
			if len(args) == 0 && !isInteractiveTerminal() && !opts.chosen() && installAsksWiFi(deviceType) {
				return markUsage(errWiFiUndecided)
			}

			var agent *localInstallAgent
			if cmd.Flags().Changed("binary") {
				if binaryPath == "" {
					return usageErrorf("--binary requires a path to a local wendy-agent ELF executable")
				}
				var err error
				agent, err = readInstallAgent(binaryPath)
				if err != nil {
					return err
				}
			}

			if closeDevice && len(args) == 2 {
				return usageErrorf("--close cannot be combined with positional [image] [drive]; install, then run 'wendy device access close'")
			}
			// A desktop or Wendy Lite target named by --device-type is refused here,
			// before --close asks for a name or says the device will start Closed.
			if label, desktop := desktopMachineLabel(deviceType); closeDevice && desktop {
				return errCloseUnsupported(label)
			}
			if closeDevice && deviceType == liteBuildDeviceType {
				return errCloseUnsupported("Wendy Lite")
			}
			if closeDevice && deviceName == "" {
				return usageErrorf("--close requires --device-name: the install finds the device by that name after first boot to check that it came up Closed")
			}
			if len(args) == 2 {
				return runOSInstallDirect(cmd.Context(), args[0], args[1], force, yesOverwriteInternal, agent)
			}
			mode := preEnrollAuto
			if cmd.Flags().Changed("pre-enroll") {
				if preEnroll {
					mode = preEnrollForced
				} else {
					mode = preEnrollSkip
				}
			}
			// --close keeps the device to this computer's key; enrolling it
			// is the owner's later step ('wendy device enroll'), so it is
			// neither combined nor offered.
			if closeDevice && mode == preEnrollForced {
				return usageErrorf("--close cannot be combined with --pre-enroll: a Closed device is enrolled by its owner afterwards with 'wendy device enroll'")
			}
			if closeDevice {
				mode = preEnrollSkip
			}
			preOpts := preEnrollOptions{mode: mode, cloudGRPC: enrollCloudGRPC}
			if closeDevice {
				seed, err := buildOwnerKeysSeed(cmd.OutOrStdout())
				if err != nil {
					return err
				}
				preOpts.ownerKeys = seed
			}
			rootfsOnlyExplicit := cmd.Flags().Changed("rootfs-only")
			// The alias lookup, the driver lookup and the device list all read the
			// master manifest; they share one download of it.
			ctx := withMainManifestMemo(cmd.Context())
			// Map an alias first so driver lookup and the install checks see the device it stands for.
			// The Wendy Lite build and a desktop target are not manifest devices, so they have no alias to look up.
			if _, desktop := desktopMachineLabel(deviceType); !desktop && deviceType != liteBuildDeviceType {
				var aliasErr error
				if deviceType, storageOverride, aliasErr = resolveInstallDeviceType(ctx, deviceType, storageOverride, prNumber); aliasErr != nil {
					return aliasErr
				}
			}
			prepared, err := prepareOSInstallDrivers(ctx, deviceType, versionFlag, nightly, prNumber, drivers)
			if err != nil {
				return err
			}
			defer prepared.close()
			if prepared != nil {
				versionFlag = prepared.version
			}
			if err := runOSInstall(ctx, cmd, nightly, deviceType, versionFlag, driveFlag, force, yesOverwriteInternal, noBmap, rootfsOnly, rootfsOnlyExplicit, storageOverride, opts, deviceName, &preOpts, prNumber, agent, buildAttrs, verbose); err != nil {
				return err
			}
			if err := prepared.installAfterBoot(cmd.Context(), deviceName); err != nil {
				return err
			}
			if len(preOpts.ownerKeys) > 0 {
				return verifyClosedAfterBoot(cmd.Context(), preOpts.closedDeviceName)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&nightly, "nightly", false, "Use nightly/prerelease builds (Wendy Lite: build the newest timestamped nightly tag)")
	cmd.Flags().BoolVar(&force, "force", false, "Skip confirmation prompt")
	cmd.Flags().BoolVar(&noBmap, "no-bmap", false, "Disable bmap-accelerated flashing even when a block map is available")
	cmd.Flags().BoolVar(&rootfsOnly, "rootfs-only", false, "Write only the SD/NVMe rootfs image; does not update Jetson QSPI boot firmware")
	cmd.Flags().StringVar(&storageOverride, "storage", "", "Force image storage variant: nvme or sd (default: auto-detect — real NVMe drives use nvme; a USB-attached drive uses the device's published image, SD for Raspberry Pi / NVMe for Jetson SSD enclosures). For jetson-agx-orin, emmc flashes the onboard eMMC over USB recovery instead of writing a drive")
	cmd.Flags().BoolVar(&yesOverwriteInternal, "yes-overwrite-internal", false, "Required to wipe an internal (non-removable) drive in non-interactive mode")
	cmd.Flags().StringVar(&deviceType, "device-type", "", "Device type from manifest (e.g. raspberry-pi-5), linux-desktop, headless-mac, or esp32 to build Wendy Lite for an ESP32 board and flash it")
	cmd.Flags().BoolVar(&verbose, "verbose", false, "Stream the full Wendy Lite build log")
	cmd.Flags().StringArrayVar(&buildAttrItems, "build-attr", nil, "Build attribute of Wendy Lite (--device-type esp32), as NAME=VALUE; answers that build question. Repeatable")
	cmd.Flags().StringVar(&versionFlag, "version", "", "WendyOS version to install (interactive if omitted); with --device-type esp32 or the ESP32 platform entry, a Wendy Lite version (X.Y.Z), a wendy-lite branch or a commit hash; default: the latest release")
	cmd.Flags().StringVar(&driveFlag, "drive", "", "Target drive path (e.g. /dev/disk4)")
	cmd.Flags().StringVar(&wifiSSID, "wifi-ssid", "", "Pre-configure a single WiFi SSID on first boot (shortcut for --wifi)")
	cmd.Flags().StringVar(&wifiPassword, "wifi-password", "", "Password for --wifi-ssid")
	cmd.Flags().StringArrayVar(&wifiEntries, "wifi", nil, "Pre-configure a WiFi network. Repeatable. Format: ssid=X[,password=Y][,priority=N][,hidden=true][,security=wpa2]")
	cmd.Flags().BoolVar(&noWifi, "no-wifi", false, "Install without WiFi (reach the device over Ethernet or USB); without a terminal, pass this or --wifi/--wifi-ssid")
	cmd.Flags().StringVar(&deviceName, "device-name", "", "Set device name on first boot (e.g. brave-dolphin)")
	cmd.Flags().BoolVar(&preEnroll, "pre-enroll", false, "Enroll with Wendy Cloud during imaging, or after reboot for ESP32 (requires 'wendy auth login')")
	cmd.Flags().BoolVar(&closeDevice, "close", false, "Start the device Closed: only this computer's local key (as owner) and keys it adds get in. Needs --device-name; USB-flashed boards only, checked after first boot; see 'wendy device access'")
	cmd.Flags().StringVar(&enrollCloudGRPC, "cloud-grpc", "", "Cloud gRPC endpoint of the auth session to use for pre-enrollment (optional when a default is set via 'wendy auth use')")
	cmd.Flags().IntVar(&prNumber, "pr", 0, "Install the image built by wendyos-builder PR #N (debug build; mutually exclusive with --nightly, --version, and positional [image] [drive])")
	cmd.Flags().StringVar(&binaryPath, "binary", "", "Path to a local Linux ELF wendy-agent binary to install instead of downloading the latest release; must match the image architecture")
	cmd.Flags().StringArrayVar(&drivers, "driver", nil, "Download a driver before flashing and upload it after first boot (repeatable; requires --device-type and --device-name)")
	cmd.AddCommand(newOSInstallPlanCmd(), newOSInstallVerifyCmd(), newOSInstallJobsCmd())

	return cmd
}

func runOSInstallDirect(ctx context.Context, imagePath string, driveID string, force bool, yesOverwriteInternal bool, agent *localInstallAgent) (retErr error) {
	ctx, finish := startActivationOperation(ctx, "install", "wendy install")
	defer func() { finish(retErr) }()
	// Verify the image file exists.
	if _, err := os.Stat(imagePath); err != nil {
		return fmt.Errorf("image file: %w", err)
	}

	// Authenticate elevation before any disk-listing or write work. On
	// Windows this offers a UAC re-launch when the current process isn't
	// elevated; on Unix it pre-caches the sudo timestamp.
	activationStep(ctx, "permission", nil)
	if err := preAuthElevation(); err != nil {
		return err
	}

	// Find the target drive.
	drives, err := listAllDrives()
	if err != nil {
		return fmt.Errorf("listing drives: %w", err)
	}

	var targetDrive *drive
	for _, d := range drives {
		if d.DevicePath == driveID {
			targetDrive = &d
			break
		}
	}
	if targetDrive == nil {
		return fmt.Errorf("drive %s not found", driveID)
	}

	if err := confirmOverwriteInternalDrive(*targetDrive, force, yesOverwriteInternal); err != nil {
		return err
	}
	if err := confirmEraseDrive(*targetDrive, force); err != nil {
		return err
	}

	stream, err := openLocalImageStream(imagePath)
	if err != nil {
		return fmt.Errorf("opening image: %w", err)
	}
	defer stream.Close()

	if stream.uncompressedSize == 0 && stream.sourcePath != "" {
		if err := measureImageWithProgress(stream); err != nil {
			if errors.Is(err, context.Canceled) {
				return err
			}
			fmt.Printf("Could not determine image size: %v\n", err)
		}
	}
	layout := stream.peekGPT()
	if err := agent.checkImage(layout, ""); err != nil {
		return err
	}
	fit, err := fitImageToDrive(stream.uncompressedSize, layout, *targetDrive)
	if err != nil {
		return err
	}

	activationStep(ctx, "flash", map[string]string{"target_selected": "true"})
	if hint := elevationHint(); hint != "" {
		installNote(os.Stdout, "%s", hint)
	}
	if err := unmountBeforeWrite(*targetDrive); err != nil {
		return err
	}
	// This mode has no progress bar; say what the long write is doing.
	installNote(os.Stdout, "Writing image to %s...", targetDrive.DevicePath)
	writeStart := time.Now()
	if err := writeImageToDisk(stream, stream.uncompressedSize, *targetDrive, fit, nil); err != nil {
		return fmt.Errorf("writing image: %w", err)
	}
	installDone(os.Stdout, "Image written", writtenDetail(fit.sequentialTotal(stream.uncompressedSize), time.Since(writeStart)))
	if agent != nil {
		updated, attached, err := provisionConfigWithRetry(ctx, *targetDrive, nil, "", nil, true, agentSeed{local: agent})
		var ejectErr error
		if attached {
			markFATVolumes(updated)
			ejectErr = ejectDisk(updated)
		}
		err, stillMounted := splitStillMounted(err)
		if err != nil {
			return errors.Join(fmt.Errorf("the OS image was written, but --binary could not be installed: %w", err), ejectErr)
		}
		if stillMounted != nil {
			return errors.Join(fmt.Errorf("the OS image and --binary were written to %s, but %w", updated.Name, stillMounted), ejectErr)
		}
		if ejectErr != nil {
			return fmt.Errorf("the OS image and --binary were written to %s, but the drive could not be ejected: %w", updated.Name, ejectErr)
		}
	} else {
		markFATVolumes(*targetDrive)
	}

	analytics.TrackStage(ctx, "image_written", "wendy install", "completed", "", nil)
	fmt.Println()
	installResult(os.Stdout, fmt.Sprintf("Installed image on %s.", targetDrive.Name))
	installNext(os.Stdout, "put the drive in the board, power it on, then run", "wendy discover")
	return nil
}

// pickerDevice is a unified entry for the device selection picker.
type pickerDevice struct {
	Name       string
	Version    string // display version (e.g. "0.10.5 (nightly)")
	RawVersion string // exact version key for manifest lookup
	IsESP32    bool
	ESP32Board string
	// ManifestPath is where a Linux device's own manifest is published. Manifest
	// is nil until loadPickedManifest reads it, once the device is chosen.
	ManifestPath string
	Manifest     *deviceManifest
}

// installedFromFlashBundle reports whether a device's manifest image is a flash
// bundle rather than a writable disk image. Such a device must not reach the
// generic download or tour flows, which would treat the bundle as an image and
// could write it to a disk. Thor and the recovery-mode Orins stay listed: both
// flows route them to their flashpack (installsFromFlashpack, the tour's native
// installer).
//
// The device-type prefix is a floor, not a fallback, so the manifest can only
// widen the set: a new EDL board is excluded without a code change here. Until
// a device's manifest is loaded, only its type can answer.
func installedFromFlashBundle(dev deviceInfo) bool {
	if isFlashBundleDeviceType(dev.Key) {
		return true
	}
	if dev.Manifest == nil {
		return false
	}
	for _, v := range []string{dev.LatestVersion, dev.NightlyVersion} {
		if v == "" {
			continue
		}
		if ver, ok := dev.Manifest.Versions[v]; ok {
			return !supportedInstallMode(ver.InstallMode)
		}
	}
	return false
}

// isFlashBundleDeviceType reports whether a device type is flashed from a bundle
// whatever its manifest says. The publisher does not yet write install_mode for
// the EDL boards it already ships, so the device type has to carry the rule: the
// prefix, or the registry for a board published under its own name.
func isFlashBundleDeviceType(deviceType string) bool {
	if _, ok := dragonwingBoardFor(deviceType); ok {
		return true
	}
	return strings.HasPrefix(deviceType, dragonwingDeviceTypePrefix)
}

// warnDeviceNotLoaded says why the device just chosen in a picker cannot be
// used yet. The picker opens again after it, so the person can retry or choose
// another device.
func warnDeviceNotLoaded(name string, cause error) {
	fmt.Fprintln(os.Stderr, tui.WarningMessage(fmt.Sprintf("Could not load the WendyOS versions for %s: %v.", name, cause)))
	fmt.Fprintln(os.Stderr, "Check your network connection, then choose it again or choose another device.")
}

// pickLinuxDevice fetches available Linux devices from the manifest and presents
// an interactive picker. Returns the selected device key and its deviceInfo,
// with the device's own manifest loaded.
func pickLinuxDevice() (string, deviceInfo, error) {
	installNote(os.Stdout, "Fetching available devices...")

	devices, err := getAvailableDevices(context.Background())
	if err != nil {
		log.Printf("WARNING: could not fetch Linux device manifest: %v", err)
	}

	var items []tui.PickerItem
	deviceMap := make(map[string]deviceInfo)

	for _, dev := range devices {
		if dev.LatestVersion == "" || installedFromFlashBundle(dev) {
			continue
		}
		deviceMap[dev.Key] = dev
		items = append(items, tui.PickerItem{
			Name:        dev.Name,
			Description: fmt.Sprintf("(latest: %s)", dev.LatestVersion),
			Value:       dev.Key,
		})
	}

	if len(items) == 0 {
		return "", deviceInfo{}, fmt.Errorf("no devices available")
	}

	// The rows came from the master manifest alone. The chosen device's own
	// manifest is read now; when it cannot be used the list opens again.
	for {
		fmt.Println()
		key, err := pickListedDeviceFn("Select a device", items)
		if err != nil {
			return "", deviceInfo{}, err
		}
		dev := deviceMap[key]
		fmt.Printf("Fetching WendyOS versions for %s...\n", dev.Name)
		if err := dev.loadManifest(context.Background()); err != nil {
			warnDeviceNotLoaded(dev.Name, err)
			continue
		}
		// Only its manifest can say that a device outside the known flash-bundle
		// types installs from a bundle, so that check waits until here.
		if installedFromFlashBundle(dev) {
			fmt.Fprintln(os.Stderr, tui.WarningMessage(fmt.Sprintf("%s installs from a flash bundle that this version of wendy cannot download. Choose another device, or update wendy.", dev.Name)))
			continue
		}
		return key, dev, nil
	}
}

// pickWendyLiteBoard asks which Wendy Lite board to install. When target is
// non-empty, only boards for that ESP32 target are offered; an empty target
// lists every catalog board with published firmware. nightly selects which
// release channel a board's firmware must be published on to be offered.
// Returns ErrUserCancelled when the user quits the picker.
func pickWendyLiteBoard(ctx context.Context, target string, nightly bool) (string, error) {
	boards, err := WendyLiteBoardsWithFirmware(ctx, nightly)
	if err != nil {
		return "", err
	}
	items := make([]tui.PickerItem, 0, len(boards))
	for _, v := range boards {
		if target != "" && v.Target != target {
			continue
		}
		items = append(items, tui.PickerItem{
			Name:    v.DisplayName + liteCloudEnrollmentLabel(v.CloudEnrollment),
			SortKey: strings.ToLower(v.DisplayName),
			Value:   v.Board,
		})
	}
	return pickFromItems("Select your board model", items)
}

func runOSInstall(ctx context.Context, cmd *cobra.Command, nightly bool, flagDeviceType, flagVersion, flagDrive string, force bool, yesOverwriteInternal bool, noBmap, rootfsOnly, rootfsOnlyExplicit bool, storageOverride string, wifi wifiCLIOptions, deviceName string, preOpts *preEnrollOptions, prNumber int, agent *localInstallAgent, buildAttrs map[string]string, verbose bool) (retErr error) {
	ctx, finish := startActivationOperation(ctx, "install", "wendy install")
	defer func() { finish(retErr) }()
	// The Wendy Lite build clones its sources: no manifest is fetched.
	liteOpts := liteBuildOptions{
		nightly: nightly, version: flagVersion, attrs: buildAttrs, wifi: wifi, deviceName: deviceName, preOpts: *preOpts,
		verbose: verbose, out: cmd.OutOrStdout(), errOut: cmd.ErrOrStderr(),
	}
	if flagDeviceType == liteBuildDeviceType {
		if err := refuseClose(*preOpts, "Wendy Lite"); err != nil {
			return err
		}
		if err := checkInstallConfirmable("flashing Wendy Lite", force); err != nil {
			return err
		}
		return runLiteBuildFn(ctx, liteOpts)
	}
	if agent != nil {
		if flagDeviceType == linuxDesktopValue || flagDeviceType == headlessMacValue {
			return usageErrorf("--binary is supported only when installing a WendyOS image")
		}
		if arch := installDeviceArchitecture(flagDeviceType); arch != "" {
			if err := agent.checkArchitecture(arch); err != nil {
				return err
			}
		}
	}
	// --device-type is only supported for Linux devices, not ESP32/Wendy Lite.
	// Rejected before any manifest fetch: the answer never depends on it.
	if isESP32Target(flagDeviceType) {
		return errESP32DeviceType
	}
	if storageOverride != "" && storageOverride != "nvme" && storageOverride != "sd" && storageOverride != "emmc" {
		return fmt.Errorf("invalid --storage %q: must be \"nvme\", \"sd\", or \"emmc\" (jetson-agx-orin only)", storageOverride)
	}
	if storageOverride == "emmc" && flagDeviceType != "" && flagDeviceType != orinDeviceType {
		return fmt.Errorf("--storage emmc is supported only for --device-type %s", orinDeviceType)
	}
	if rootfsOnly && storageOverride == "emmc" {
		return fmt.Errorf("--rootfs-only cannot write eMMC; eMMC is available only through full recovery")
	}
	if isT234RecoveryDevice(flagDeviceType) && !rootfsOnly {
		if err := rejectRecoveryDriveFlags(flagDrive, noBmap, yesOverwriteInternal); err != nil {
			return err
		}
	}

	// AGX Thor flashes over USB recovery (not a drive), via its own flashpack
	// artifact and device selection — a separate path from the disk-image flow below.
	if flagDeviceType == thorDeviceType {
		if rootfsOnly {
			return fmt.Errorf("--rootfs-only is not available for Jetson AGX Thor")
		}
		if err := rejectRecoveryDriveFlags(flagDrive, noBmap, yesOverwriteInternal); err != nil {
			return err
		}
		if storageOverride != "" {
			return fmt.Errorf("--storage does not apply to Jetson AGX Thor recovery")
		}
		return installThor(ctx, flagVersion, nightly, force, wifi, deviceName, preOpts, prNumber, agent)
	}

	// The Dragonwing flashes over EDL from a qcomflash bundle, not to a drive.
	if board, ok := dragonwingBoardFor(flagDeviceType); ok {
		if err := checkDragonwingFlags(board, rootfsOnly, flagDrive, noBmap, yesOverwriteInternal, storageOverride); err != nil {
			return err
		}
		return installDragonwing(ctx, board, flagVersion, nightly, force, prNumber, wifi, deviceName, preOpts, agent)
	}

	// Linux Desktop and Headless Mac print an agent.sh command, so they need no
	// manifest. Not under --pr, where the picker does not offer them either: a
	// PR builds no agent installer, and the device list below says so.
	if label, ok := desktopMachineLabel(flagDeviceType); ok && prNumber == 0 {
		return installDesktop(ctx, *preOpts, deviceName, label)
	}
	installNote(os.Stdout, "Fetching available devices...")

	// Fetch Linux devices from GCS manifest — the per-PR manifest when --pr is
	// set, otherwise the standard release manifest. Only the master manifest is
	// read here: the device that gets chosen has its own manifest read then.
	var linuxDevices []deviceInfo
	var err error
	if prNumber > 0 {
		linuxDevices, err = getAvailablePRDevices(ctx, prNumber)
	} else {
		linuxDevices, err = getAvailableDevices(ctx)
	}
	if err != nil {
		log.Printf("WARNING: could not fetch Linux device manifest: %v", err)
	}

	// Build picker items.
	var items []tui.PickerItem
	deviceMap := make(map[string]pickerDevice)

	for _, dev := range linuxDevices {
		rawVersion := dev.LatestVersion
		displayVersion := "(" + rawVersion + ")"
		if nightly && dev.NightlyVersion != "" {
			rawVersion = dev.NightlyVersion
			displayVersion = "(" + rawVersion + ", nightly)"
		}
		if rawVersion == "" {
			continue // skip devices with no available version
		}

		pd := pickerDevice{
			Name:         dev.Name,
			Version:      displayVersion,
			RawVersion:   rawVersion,
			ManifestPath: dev.ManifestPath,
		}
		deviceMap[dev.Key] = pd

		items = append(items, tui.PickerItem{
			Name:        dev.Name,
			Description: displayVersion,
			Section:     "WendyOS",
			SortKey:     "0_wendyos_" + strings.ToLower(dev.Name),
			Value:       dev.Key,
		})
	}

	// When --device-type is not provided, also offer ESP32 entries in the picker.
	// Never under --pr: firmware isn't a PR build target and installESP32Firmware
	// ignores prNumber, so offering ESP32 here would silently install release
	// firmware instead of a PR build.
	if flagDeviceType == "" && prNumber == 0 {
		liteItems, wliteBoards := litePickerItems(ctx, nightly)
		for _, v := range wliteBoards {
			deviceMap["wlite_"+v.Board] = pickerDevice{
				Name:       v.DisplayName,
				Version:    v.Version,
				IsESP32:    true,
				ESP32Board: v.Board,
			}
		}
		items = append(items, liteItems...)

		items = append(items, tui.PickerItem{
			Name:        "Linux Desktop",
			Description: "Install wendy-agent on an existing Linux machine",
			Section:     "Linux Desktop",
			SortKey:     "2_linux_desktop",
			Value:       linuxDesktopValue,
		})

		items = append(items, tui.PickerItem{
			Name:        "Headless Mac",
			Description: "Install wendy-agent on an existing Mac (Apple Silicon)",
			Section:     "Headless Mac",
			SortKey:     "3_headless_mac",
			Value:       headlessMacValue,
		})
	}

	// Resolve device — use flag or interactive picker.
	var selected string
	if flagDeviceType != "" {
		if _, ok := deviceMap[flagDeviceType]; !ok {
			var available []string
			for k, d := range deviceMap {
				if !d.IsESP32 {
					available = append(available, k)
				}
			}
			if prNumber == 0 {
				available = append(available, liteBuildDeviceType)
			}
			sort.Strings(available)
			if prNumber > 0 {
				return fmt.Errorf("device %q not built by PR %d (built: %s)", flagDeviceType, prNumber, strings.Join(available, ", "))
			}
			return fmt.Errorf("device type %q not found in manifest; available: %s", flagDeviceType, strings.Join(available, ", "))
		}
		selected = flagDeviceType
		if err := loadPickedManifest(ctx, deviceMap, selected); err != nil {
			return deviceManifestError(deviceMap[selected].Name, err)
		}
	} else {
		if len(items) == 0 {
			return fmt.Errorf("no devices available")
		}

		// The rows came from the master manifest alone. The chosen device's own
		// manifest is read now; when that fails the list opens again.
		for {
			selected, err = pickInstallDeviceFn(items)
			if err != nil {
				return err
			}

			if target, ok := strings.CutPrefix(selected, "wlite_target_"); ok {
				if err := requireInstallChoice("choosing a Wendy Lite board", "Wendy Lite installs only from the interactive picker"); err != nil {
					return err
				}
				board, err := pickWendyLiteBoard(ctx, target, nightly)
				if err != nil {
					return err
				}
				selected = "wlite_" + board
			}

			err = loadPickedManifest(ctx, deviceMap, selected)
			if err == nil {
				break
			}
			warnDeviceNotLoaded(deviceMap[selected].Name, err)
		}
	}

	if agent != nil {
		if selected == linuxDesktopValue || selected == headlessMacValue || deviceMap[selected].IsESP32 || strings.HasPrefix(selected, "wlite_") {
			return usageErrorf("--binary is supported only when installing a WendyOS image")
		}
		if arch := installDeviceArchitecture(selected); arch != "" {
			if err := agent.checkArchitecture(arch); err != nil {
				return err
			}
		}
	}

	if o, ok := liteBuildOptionsFor(selected, liteOpts); ok {
		if err := checkLiteBuildFlags(cmd, liteBuildDeviceType, false, len(buildAttrs) > 0); err != nil {
			return err
		}
		if err := refuseClose(*preOpts, "Wendy Lite"); err != nil {
			return err
		}
		return runLiteBuildFn(ctx, o)
	}
	if len(buildAttrs) > 0 {
		return usageErrorf("--build-attr applies only to the Wendy Lite build (--device-type %s)", liteBuildDeviceType)
	}

	// Thor flashes over USB recovery via its flashpack, never to a drive. The
	// interactive picker reaches here too (the flag is empty), so route it to
	// installThor here as well — otherwise it falls through to the disk-image
	// flow and dd's the wrong artifact onto an external drive.
	if selected == thorDeviceType {
		if rootfsOnly {
			return fmt.Errorf("--rootfs-only is not available for Jetson AGX Thor")
		}
		if err := rejectRecoveryDriveFlags(flagDrive, noBmap, yesOverwriteInternal); err != nil {
			return err
		}
		if storageOverride != "" {
			return fmt.Errorf("--storage does not apply to Jetson AGX Thor recovery")
		}
		return installThor(ctx, flagVersion, nightly, force, wifi, deviceName, preOpts, prNumber, agent)
	}

	// Same for the Dragonwing: the picker reaches here with the flag empty, so
	// route it away from the disk-image flow that would dd the bundle onto a drive.
	if board, ok := dragonwingBoardFor(selected); ok {
		if err := checkDragonwingFlags(board, rootfsOnly, flagDrive, noBmap, yesOverwriteInternal, storageOverride); err != nil {
			return err
		}
		return installDragonwing(ctx, board, flagVersion, nightly, force, prNumber, wifi, deviceName, preOpts, agent)
	}
	// A flash-bundle board with no registry entry has no install path here, and
	// falling through would write its bundle to a drive. A version that declares
	// the same through install_mode is refused by checkInstallMode below.
	if isFlashBundleDeviceType(selected) {
		return fmt.Errorf("%s installs from a flash bundle this version of wendy cannot write; update wendy", selected)
	}

	if selected == linuxDesktopValue {
		return installDesktop(ctx, *preOpts, deviceName, linuxDesktopMachineLabel)
	}

	if selected == headlessMacValue {
		return installDesktop(ctx, *preOpts, deviceName, headlessMacMachineLabel)
	}

	device := deviceMap[selected]

	if device.IsESP32 {
		if err := refuseClose(*preOpts, "Wendy Lite"); err != nil {
			return err
		}
		return installESP32Firmware(ctx, nightly, flagVersion, device.ESP32Board, serialsession.Board{}, wifi, deviceName, *preOpts)
	}
	if storageOverride == "emmc" && selected != orinDeviceType {
		return fmt.Errorf("--storage emmc is supported only for --device-type %s", orinDeviceType)
	}

	selectedVersion := device.RawVersion
	if flagVersion != "" {
		selectedVersion = flagVersion
	}
	ver, ok := device.Manifest.Versions[selectedVersion]
	if !ok {
		return fmt.Errorf("version %q not found for %s", selectedVersion, device.Name)
	}
	if err := checkInstallMode(selectedVersion, ver.InstallMode); err != nil {
		return err
	}
	if rootfsOnly && !isT234RecoveryDevice(selected) {
		return fmt.Errorf("--rootfs-only is supported only for Jetson Orin recovery targets")
	}
	if isT234RecoveryDevice(selected) && storageOverride == "emmc" && ver.InstallMode != "recovery" {
		return fmt.Errorf("version %s does not publish an eMMC recovery flashpack", selectedVersion)
	}
	if isT234RecoveryDevice(selected) && ver.InstallMode != "recovery" && !rootfsOnly {
		// The version has no recovery flashpack, so its legacy SD/NVMe image is
		// the only way to install it. Fall back to rootfs-only imaging instead
		// of making the user rediscover the flag — unless they explicitly
		// pinned --rootfs-only=false, which asks for a flash this version
		// cannot deliver.
		if rootfsOnlyExplicit {
			return fmt.Errorf("version %s predates full recovery flashpacks and cannot flash boot firmware; drop --rootfs-only=false or pick a newer version", selectedVersion)
		}
		fmt.Fprintln(os.Stderr, tui.WarningMessage(fmt.Sprintf("Version %s predates full recovery flashpacks; falling back to its SD/NVMe OS image. QSPI boot firmware will not be updated.", selectedVersion)))
		rootfsOnly = true
		// Windows: the raw disk write needs elevation, and the UAC relaunch
		// starts a fresh process — pin the device and fallback mode on the
		// child's command line so the elevated instance resumes at the
		// storage question. No-op on Unix.
		if err := elevateForT234Flash(selected, true); err != nil {
			return err
		}
	}
	// Interactively choose the flash mode for Jetson Orin recovery targets so users
	// don't have to know the --rootfs-only flag. shouldPromptFlashMode skips it
	// whenever a flag already pins the mode or we're non-interactive, keeping
	// today's behavior unchanged.
	if shouldPromptFlashMode(selected, ver.InstallMode, rootfsOnlyExplicit, storageOverride, isInteractiveTerminal()) {
		rootfsOnly, err = chooseT234FlashMode()
		if err != nil {
			return err // ErrUserCancelled -> clean exit
		}
		if rootfsOnly {
			// Windows: the raw disk write needs elevation, and the UAC relaunch
			// starts a fresh process — elevate now with the device and mode
			// pinned on the child's command line so the elevated instance
			// resumes at the storage question instead of re-asking these. The
			// full-recovery choice elevates below, after its flag validation.
			if err := elevateForT234Flash(selected, true); err != nil {
				return err
			}
		}
	}
	if isT234RecoveryDevice(selected) && ver.InstallMode == "recovery" && !rootfsOnly {
		if err := rejectRecoveryDriveFlags(flagDrive, noBmap, yesOverwriteInternal); err != nil {
			return err
		}
		// Windows: elevate now, before the remaining wizard questions. The UAC
		// relaunch starts a fresh process in a new console, so any answers
		// already given would have to be re-entered there; the device choice
		// and flash mode carry over as --device-type/--rootfs-only. Pinning
		// the mode also keeps the elevated child (whose fresh console IS
		// interactive) from raising the flash-mode prompt a non-interactive
		// parent never showed.
		if err := elevateForT234Flash(selected, false); err != nil {
			return err
		}
		storage, err := chooseT234RecoveryStorage(selected, storageOverride)
		if err != nil {
			return err
		}
		artifact, err := getRecoveryFlashpackInfo(device.Manifest, selected, selectedVersion, storage)
		if err != nil {
			return err
		}
		return installOrinRestartable(ctx, t234InstallOptions{
			DeviceType: selected, DeviceName: device.Name, Version: selectedVersion,
			Storage: storage, Artifact: artifact, Force: force, WiFi: wifi,
			RequestedName: deviceName, PreEnroll: preOpts, Agent: agent, Nightly: nightly,
		})
	}
	if isT234RecoveryDevice(selected) && rootfsOnly {
		// The legacy-version fallback above prints its own QSPI notice, and
		// recommending full recovery would be wrong there — the version has
		// no flashpack to recover with.
		if ver.InstallMode == "recovery" {
			installWarn(os.Stderr, "Rootfs only: Jetson boot firmware (QSPI) is not updated. Use full recovery to update it.")
		}
		storageOverride, err = chooseT234RootfsOnlyStorage(selected, storageOverride)
		if err != nil {
			return err
		}
	}
	return installLinuxImage(ctx, selected, device, nightly, flagVersion, flagDrive, force, yesOverwriteInternal, noBmap, rootfsOnly, storageOverride, wifi, deviceName, *preOpts, agent)
}

// loadPickedManifest reads the chosen device's own manifest when the rest of
// runOSInstall reads it: for a disk image or an Orin. Thor and the flash-bundle
// boards resolve their artifact themselves, and the other choices have no
// manifest.
func loadPickedManifest(ctx context.Context, deviceMap map[string]pickerDevice, selected string) error {
	device, ok := deviceMap[selected]
	if !ok || device.IsESP32 || device.Manifest != nil || selected == thorDeviceType || isFlashBundleDeviceType(selected) {
		return nil
	}
	fmt.Printf("Fetching WendyOS versions for %s...\n", device.Name)
	dm, err := fetchDeviceManifestContext(ctx, device.ManifestPath)
	if err != nil {
		return err
	}
	device.Manifest = dm
	deviceMap[selected] = device
	return nil
}

func rejectRecoveryDriveFlags(drive string, noBmap, overwriteInternal bool) error {
	var flags []string
	if drive != "" {
		flags = append(flags, "--drive")
	}
	if noBmap {
		flags = append(flags, "--no-bmap")
	}
	if overwriteInternal {
		flags = append(flags, "--yes-overwrite-internal")
	}
	if len(flags) > 0 {
		return fmt.Errorf("%s require --rootfs-only; full recovery selects storage on the Jetson over USB", strings.Join(flags, ", "))
	}
	return nil
}

// shouldPromptFlashMode reports whether to interactively ask the user to choose
// between full USB recovery (firmware + OS) and rootfs-only imaging. It fires
// only for Jetson Orin recovery targets when full recovery is actually available
// (InstallMode == "recovery"), the user did not pin the mode via --rootfs-only,
// the mode is not already forced by --storage emmc (full recovery only), and we
// have an interactive terminal. Non-interactive runs and any explicit flag keep
// today's behavior untouched.
func shouldPromptFlashMode(deviceType, installMode string, rootfsOnlyExplicit bool, storageOverride string, interactive bool) bool {
	return isT234RecoveryDevice(deviceType) &&
		installMode == "recovery" &&
		!rootfsOnlyExplicit &&
		storageOverride != "emmc" &&
		interactive
}

// chooseT234FlashMode prompts the user to pick between OS-image-only imaging
// and a full recovery flash (firmware + OS), returning rootfsOnly=true for the
// image-only choice. Image-only is listed first because it is the common case;
// a full flash needs the device jumpered into recovery mode. A cancelled picker
// surfaces ErrUserCancelled, which the top-level command maps to a clean exit.
func chooseT234FlashMode() (rootfsOnly bool, err error) {
	choice, err := pickFromItems("Select flash mode", t234FlashModeItems())
	if err != nil {
		return false, err // ErrUserCancelled propagates unchanged
	}
	return choice == "rootfs", nil
}

// t234FlashModeItems are chooseT234FlashMode's rows. The full flash runs over
// the Jetson's recovery USB-C port, not a UART.
func t234FlashModeItems() []tui.PickerItem {
	return []tui.PickerItem{
		{Name: "OS image only (no firmware update)", Description: "Write to an NVMe/SD drive attached to this computer", Value: "rootfs"},
		{Name: "Full flash over USB-C", Description: "Updates boot firmware + OS (device in recovery mode)", Value: "full"},
	}
}

func chooseT234RecoveryStorage(device, override string) (string, error) {
	if device == orinNanoDeviceType {
		if override != "" && override != "nvme" {
			return "", fmt.Errorf("%s recovery supports NVMe only", orinNanoDeviceType)
		}
		return "nvme", nil
	}
	if device != orinDeviceType {
		return "", fmt.Errorf("unsupported T234 recovery device %q", device)
	}
	if override == "nvme" || override == "emmc" {
		return override, nil
	}
	if override != "" {
		return "", fmt.Errorf("%s recovery storage must be nvme or emmc", orinDeviceType)
	}
	if !isInteractiveTerminal() {
		return "", fmt.Errorf("--storage nvme or --storage emmc is required for noninteractive AGX Orin recovery")
	}
	return pickFromItems("Select recovery storage", []tui.PickerItem{
		{Name: "NVMe SSD", Description: "erase QSPI and the installed NVMe", Value: "nvme"},
		{Name: "Onboard eMMC", Description: "erase QSPI and onboard eMMC", Value: "emmc"},
	})
}

func chooseT234RootfsOnlyStorage(device, override string) (string, error) {
	switch device {
	case orinNanoDeviceType:
		if override == "" {
			return "nvme", nil
		}
		if override == "nvme" || override == "sd" {
			return override, nil
		}
		return "", fmt.Errorf("%s rootfs-only imaging supports NVMe or SD", orinNanoDeviceType)
	case orinDeviceType:
		if override == "" || override == "nvme" {
			return "nvme", nil
		}
		return "", fmt.Errorf("%s rootfs-only imaging supports NVMe only", orinDeviceType)
	default:
		return "", fmt.Errorf("unsupported T234 rootfs-only device %q", device)
	}
}

// installLinuxImage handles the Linux device path: pick version → pick drive → download → write.
// nightly, flagVersion, flagDrive, and force allow skipping the corresponding interactive prompts.
func installLinuxImage(ctx context.Context, deviceKey string, device pickerDevice, nightly bool, flagVersion, flagDrive string, force bool, yesOverwriteInternal bool, noBmap, rootfsOnly bool, storageOverride string, wifi wifiCLIOptions, deviceName string, preOpts preEnrollOptions, agent *localInstallAgent) error {
	if len(preOpts.ownerKeys) > 0 {
		return errCloseOnDrive
	}
	// Authenticate elevation up front so we don't pay for the multi-hundred-MB
	// image download just to discover the user can't write to a raw disk. On
	// Windows this offers a UAC re-launch when not elevated; on Unix it
	// pre-caches the sudo timestamp.
	activationStep(ctx, "permission", nil)
	if err := preAuthElevation(); err != nil {
		return err
	}
	// The download can take minutes or hours, which is longer than the default
	// sudo credential cache window. Refresh in the background so the cached
	// timestamp never expires before writeImageToDisk runs.
	elevationCtx, cancelElevation := context.WithCancel(ctx)
	defer cancelElevation()
	keepElevationAlive(elevationCtx)

	// Step 1: Resolve version — use flag, nightly shortcut, or pick interactively.
	selectedVersion := device.RawVersion // default: latest (or nightly if --nightly)
	if flagVersion != "" {
		// Validate the requested version exists in the manifest.
		if _, ok := device.Manifest.Versions[flagVersion]; !ok {
			return fmt.Errorf("version %q not found for %s", flagVersion, device.Name)
		}
		selectedVersion = flagVersion
	}

	activationStep(ctx, "select_target", nil)
	// Step 2: Resolve target drive — use flag or interactive picker.
	var targetDrive drive
	if flagDrive != "" {
		drives, err := listAllDrives()
		if err != nil {
			return fmt.Errorf("listing drives: %w", err)
		}
		var found bool
		for _, d := range drives {
			if d.DevicePath == flagDrive {
				targetDrive = d
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("drive %s not found", flagDrive)
		}
	} else {
		selectedDrive, err := pickExternalDrive(ctx)
		if err != nil {
			return err
		}
		targetDrive = selectedDrive
	}

	// Step 3: Choose the image, settle first boot and confirm the erase.
	settled, err := settleDiskInstall(ctx, deviceKey, device, selectedVersion, targetDrive, rootfsOnly, noBmap, storageOverride, wifi, deviceName, preOpts, force, yesOverwriteInternal)
	if err != nil {
		return err
	}
	storage, imgInfo := settled.storage, settled.imgInfo
	provCreds, provDeviceName, provisioningJSON := settled.creds, settled.name, settled.provisioningJSON

	activationStep(ctx, "download", map[string]string{"target_selected": "true"})
	// Step 5a/5b: Settle the image and block map to write (resolveFlashSource).
	// A stream is only opened when the seekable path is not used; for a
	// compressed stream, measure the size when no bmap is used (a usable bmap's
	// ImageSize is the exact total).
	src, err := resolveFlashSource(deviceKey, selectedVersion, storage, imgInfo, noBmap)
	if err != nil {
		return err
	}
	seekableZst, seekableBmap, seekableTotal := src.seekableZst, src.seekableBmap, src.seekableTotal
	stream, bmapPath, imageSize := src.stream, src.bmapPath, src.imageSize
	if stream != nil {
		defer stream.Close()

		// Without a usable bmap the full image is written, so its size must be known.
		if bmapPath == "" && stream.uncompressedSize == 0 && stream.sourcePath != "" {
			if err := measureImageWithProgress(stream); err != nil {
				if errors.Is(err, context.Canceled) {
					return err
				}
				fmt.Printf("Could not determine image size: %v\n", err)
			}
		}
		if stream.uncompressedSize > 0 {
			imageSize = stream.uncompressedSize
		}
	}

	// Step 5c: Refuse a drive too small for the image before anything is
	// written. A GPT image is measured by its partitions, not by the disk its
	// header declares, and may then go onto a smaller drive (WDY-3974).
	var layout *imageGPT
	if seekableZst != "" {
		layout = readImageGPTFrom(func() (io.ReadCloser, error) { return openSeekableZstd(seekableZst) })
	} else {
		layout = stream.peekGPT()
	}
	if err := agent.checkImage(layout, deviceKey); err != nil {
		return err
	}
	fit, err := fitImageToDrive(imageSize, layout, targetDrive)
	if err != nil {
		return err
	}

	if err := unmountBeforeWrite(targetDrive); err != nil {
		return err
	}

	activationStep(ctx, "flash", nil)
	// Step 6: Write image to drive with progress bar.
	writeProg := tui.NewProgress("Writing to " + targetDrive.DevicePath).Transient()
	if seekableZst != "" || bmapPath != "" {
		// a bmap failure falls back and its reason is printed then; suppress the TUI error render
		writeProg = writeProg.WithoutErrorView()
	}
	writeStart := time.Now()

	// Track how far the fast path got and which path ran, so a failure can
	// report the offset it reached and frame the primary error (WDY-1841).
	var lastWritten atomic.Int64
	var writeTotal int64
	var fastPathLabel string
	switch {
	case seekableZst != "":
		writeTotal, fastPathLabel = seekableTotal, "seekable block-map write"
	case bmapPath != "":
		writeTotal, fastPathLabel = imageSize, "block-map write"
	default:
		writeTotal, fastPathLabel = fit.sequentialTotal(stream.uncompressedSize), "image write"
	}

	primaryErr, uiErr := runProgress("Writing to "+targetDrive.DevicePath, writeProg, func(send func(tui.ProgressUpdateMsg)) error {
		progress := func(written int64) {
			lastWritten.Store(written)
			if seekableZst != "" {
				var pct float64
				if seekableTotal > 0 {
					pct = float64(written) / float64(seekableTotal)
				}
				send(tui.ProgressUpdateMsg{
					Percent: pct,
					Written: written,
					Total:   seekableTotal,
				})
			} else if bmapPath == "" && writeTotal < stream.uncompressedSize {
				// The sequential write stops at the drive's end.
				send(tui.ProgressUpdateMsg{
					Percent: float64(written) / float64(writeTotal),
					Written: written,
					Total:   writeTotal,
				})
			} else if msg, ok := stream.writeProgressMsg(written); ok {
				send(msg)
			}
		}
		switch {
		case seekableZst != "":
			return writeImageWithBmapSeekable(seekableZst, seekableBmap, targetDrive, fit, progress)
		case bmapPath != "":
			return writeImageWithBmap(stream, stream.uncompressedSize, targetDrive, bmapPath, fit, progress)
		default:
			return writeImageToDisk(stream, stream.uncompressedSize, targetDrive, fit, progress)
		}
	})
	if uiErr != nil {
		return uiErr
	}

	if primaryErr != nil {
		// User cancellation is not a write failure: don't classify it, and
		// don't start a full-image fallback write on a flash the user just
		// cancelled (same handling as the measure step above).
		if errors.Is(primaryErr, context.Canceled) {
			return primaryErr
		}

		// Frame the primary (fast-path) error with the offset it reached. This
		// error is never discarded again below — it is the real failure, and
		// WDY-1841 was caused by dropping it in favor of the fallback's error.
		primary := framePrimaryFlashError(fastPathLabel, lastWritten.Load(), writeTotal, primaryErr)

		// The image landed but its GPT could not be rewritten for the drive:
		// writing the image again would end the same way.
		var relocErr *gptRelocationError
		if errors.As(primaryErr, &relocErr) {
			return primary
		}

		// A device-level failure (permissions, a read-only card lock, no space,
		// the device vanished, an I/O error, a short write) means the dd fallback
		// writes to the same broken device and cannot succeed — skip it and fail
		// fast with the real error plus actionable hints. Integrity failures
		// (bmap checksum/size mismatch) and unrecognized causes still fall back.
		if isDeviceFlashFailure(primaryErr) {
			return fmt.Errorf("%w\n%s", primary, flashDeviceFailureHint)
		}

		// Bmap write failed (typically a checksum mismatch between the published
		// bmap and the actual image). Fall back to a full sequential dd write.
		// For the seekable-zstd path the .zst is already on disk — open it as a
		// sequential reader to avoid re-downloading the full image. For the regular
		// bmap path the zip is also already cached. Either file is hashed again
		// first: the mismatch may be the cached file's, and then it must not be
		// written in full.
		var fallbackReader io.Reader
		var fallbackSize int64
		var fallbackCloser io.Closer
		switch {
		case seekableZst != "":
			if verr := recheckCachedImage(seekableZst, imgInfo.ZstChecksum); verr != nil {
				return fmt.Errorf("%w; full-image fallback skipped: %v", primary, verr)
			}
			si, ferr := openSeekableZstd(seekableZst)
			if ferr != nil {
				return fmt.Errorf("%w; could not open image for full-image fallback: %v", primary, ferr)
			}
			fallbackReader, fallbackSize, fallbackCloser = si, si.Size(), si
		case bmapPath != "":
			cachePath, ferr := resolveOSImage(deviceKey, imgInfo)
			if ferr != nil {
				return fmt.Errorf("%w; could not open image for full-image fallback: %v", primary, ferr)
			}
			if verr := recheckCachedImage(cachePath, imgInfo.Checksum); verr != nil {
				return fmt.Errorf("%w; full-image fallback skipped: %v", primary, verr)
			}
			fs, ferr := openLocalImageStream(cachePath)
			if ferr != nil {
				return fmt.Errorf("%w; could not open image for full-image fallback: %v", primary, ferr)
			}
			fallbackReader, fallbackSize, fallbackCloser = fs, fs.uncompressedSize, fs
		default:
			// Plain dd primary (no bmap): there is no faster path to fall back
			// from, so surface the framed primary error directly.
			return primary
		}
		defer fallbackCloser.Close()
		fallbackFit, err := fitImageToDrive(fallbackSize, layout, targetDrive)
		if err != nil {
			return fmt.Errorf("%w; full-image fallback skipped: %v", primary, err)
		}
		announceFastWriteFallback(os.Stdout, primary)
		fallbackTotal := fallbackFit.sequentialTotal(fallbackSize)
		writeTotal = fallbackTotal
		fallbackProg := tui.NewProgress("Writing to " + targetDrive.DevicePath).Transient()
		fallbackErr, uiErr := runProgress("Writing to "+targetDrive.DevicePath, fallbackProg, func(send func(tui.ProgressUpdateMsg)) error {
			return writeImageToDisk(fallbackReader, fallbackSize, targetDrive, fallbackFit, func(written int64) {
				if fallbackTotal > 0 {
					send(tui.ProgressUpdateMsg{
						Percent: float64(written) / float64(fallbackTotal),
						Written: written,
						Total:   fallbackTotal,
					})
				}
			})
		})
		if uiErr != nil {
			return uiErr
		}
		if fallbackErr != nil {
			// Both writes failed: surface the primary (real) error AND the
			// fallback's, clearly labeled, so we never again debug the wrong one.
			return combineFlashFailure(primary, fallbackErr)
		}
	}

	installDone(os.Stdout, "Image written", writtenDetail(writeTotal, time.Since(writeStart)))
	analytics.TrackStage(ctx, "image_written", "wendy install", "completed", "", nil)
	activationStep(ctx, "provision", nil)
	hasProvisioningData := agent != nil || len(preOpts.ownerKeys) > 0 || provisioningRequired(provCreds, provDeviceName, provisioningJSON)
	var provisionErr error
	// The drive can drop off the bus during provisioning and come back under a
	// new device path; provisionConfigWithRetry reports where it is now, or
	// that it never came back — then its old path may name another disk.
	attached := true

	if !configPartitionSupported {
		// writeConfigPartition is not supported on this platform. Skip the
		// agent download — paying 5–30s of network for a guaranteed-skipped
		// step is the bug from WDY-1118.
		if hasProvisioningData {
			return errors.Join(fmt.Errorf("the OS image was written to %s, but --binary, --wifi, --device-name, --pre-enroll and --close cannot be applied on this platform: writing to the device's config partition is not supported here. Re-run on a platform that supports config-partition provisioning to apply provisioning, or omit those flags to image without provisioning", targetDrive.Name), ejectDisk(targetDrive))
		}
		fmt.Println()
		installWarn(os.Stdout, "First-boot settings can't be written on this platform. The device will run the agent in the image and update it after first boot.")
	} else {
		// A provisioning failure is not a flash failure: the OS image already
		// landed on the drive above. provisionConfigWithRetry warns and offers
		// an interactive retry rather than aborting, so the user knows the
		// device still boots. It returns an error only when the user asked for
		// provisioning and it was not applied — reported below, after the eject,
		// so the drive is still safe to remove.
		seed := agentSeed{local: agent, nightly: nightly, arch: installDeviceArchitecture(deviceKey), ownerKeys: preOpts.ownerKeys}
		targetDrive, attached, provisionErr = provisionConfigWithRetry(ctx, targetDrive, provCreds, provDeviceName, provisioningJSON, hasProvisioningData, seed)
	}

	var ejectErr error
	if attached {
		markFATVolumes(targetDrive)
		ejectErr = ejectDisk(targetDrive)
	}

	if err := diskInstallResult(device.Name+" "+imgInfo.Version, targetDrive.Name, provisionErr, ejectErr); err != nil {
		return err
	}

	fmt.Println()
	installResult(os.Stdout, fmt.Sprintf("Installed WendyOS %s on %s.", imgInfo.Version, targetDrive.Name))
	installNext(os.Stdout, "put the drive in the board, power it on, then run", "wendy discover")
	return nil
}

// diskInstallResult is how a disk install that wrote its image ends; nil means
// the drive may be removed.
func diskInstallResult(what, where string, provisionErr, ejectErr error) error {
	provisionErr, stillMounted := splitStillMounted(provisionErr)
	switch {
	// Requested provisioning that never reached the card is a failed install:
	// the device would boot with none of the configuration the user asked for,
	// and reporting success here is what made WendyOS#1562 look like a device
	// bug. The image itself is fine, which the provisioning warning already said.
	case provisionErr != nil:
		return errors.Join(fmt.Errorf("%s was written to %s, but the requested provisioning was not applied: %w",
			what, where, provisionErr), ejectErr)
	// Telling the user to remove a drive that is still mounted invites losing
	// the config partition writes that have not reached the media yet.
	case stillMounted != nil:
		return errors.Join(fmt.Errorf("%s was written to %s, but %w", what, where, stillMounted), ejectErr)
	case ejectErr != nil:
		return fmt.Errorf("%s and its first-boot configuration were written to %s, but the drive could not be ejected: %w",
			what, where, ejectErr)
	}
	return nil
}

// flashSource is what installLinuxImage writes: the seekable .zst and its
// block map, or else a sequential stream, written through the block map at
// bmapPath when one is usable.
type flashSource struct {
	seekableZst, seekableBmap string
	seekableTotal             int64
	stream                    *imageStream
	bmapPath                  string
	// imageSize is the block map's image size when one is used, else 0.
	imageSize int64
}

// resolveFlashSource resolves the image and block map for img from the cache,
// downloading what is missing. The caller closes the returned stream.
func resolveFlashSource(deviceKey, version, storage string, img *imageInfo, noBmap bool) (*flashSource, error) {
	src := &flashSource{}
	// localZst is the seekable .zst once it is on disk. It decompresses to the
	// full image (current manifests publish the same file as the image), so a
	// full write streams it rather than downloading the image again (WDY-4088).
	var localZst string
	// Step 5a: Prefer the seekable-zstd fast path. When the manifest advertises a
	// .zst for this storage plus a usable bmap (and --no-bmap wasn't passed), we
	// download only the .zst + bmap and write mapped ranges, skipping holes —
	// and crucially we do NOT download the full .zip image at all.
	if !noBmap && img.ZstURL != "" && img.BmapURL != "" {
		zstPath, zerr := resolveSeekableZst(deviceKey, version, storage, img.ZstURL, img.ZstChecksum)
		// A download that is not the published image is an error, not a reason
		// to fetch the full image: current manifests publish the same file as
		// both, so that download would fail the same way.
		var mismatch *imageChecksumError
		if errors.As(zerr, &mismatch) {
			return nil, zerr
		}
		bmapCandidate, berr := osCachedBmapPath(deviceKey, version, storage)
		if zerr == nil {
			localZst = zstPath
		}
		switch {
		case zerr != nil:
			installNote(os.Stdout, "could not fetch seekable image (%v); flashing the full image.", zerr)
		case berr != nil:
			installNote(os.Stdout, "cannot resolve block-map cache path (%v); flashing the full image.", berr)
		default:
			var parsed *Bmap
			if derr := downloadBmap(img.BmapURL, bmapCandidate); derr != nil {
				// A block map an earlier run cached will do if it is for an image
				// of this size; the write still checks every range's checksum.
				if parsed = cachedBmapFor(bmapCandidate, zstPath); parsed != nil {
					installNote(os.Stdout, "could not fetch block map (%v); using the cached copy.", derr)
				} else {
					installNote(os.Stdout, "could not fetch block map (%v); flashing the full image.", derr)
				}
			} else if b, perr := parseBmap(readFileOrNil(bmapCandidate)); perr != nil {
				installNote(os.Stdout, "block map unusable (%v); flashing the full image.", perr)
			} else {
				parsed = b
			}
			if parsed != nil {
				src.seekableZst, src.seekableBmap, src.seekableTotal = zstPath, bmapCandidate, mappedBytes(parsed)
				src.imageSize = parsed.ImageSize
			}
		}
	} else if img.ZstURL != "" {
		// --no-bmap, or no block map published: a cached .zst is still the image.
		if cached, err := osCachedZstPath(deviceKey, version, storage); err == nil && cachedImageUsable(cached, img.ZstChecksum) {
			installDone(os.Stdout, "Image ready", "(cached)")
			localZst = cached
		}
	}

	// Step 5b: Fallback path — write the full image, resolving the .zip/.img
	// stream only when NOT using the seekable path (so the seekable path never
	// downloads the .zip), and prepare the legacy block map for it.
	if src.seekableZst != "" {
		return src, nil
	}
	if localZst != "" {
		stream, err := streamZstdImage(localZst)
		if err == nil {
			src.stream = stream
			return src, nil
		}
		installNote(os.Stdout, "could not open %s (%v); flashing the full image.", localZst, err)
	}
	stream, err := openOSImageStream(deviceKey, img)
	if err != nil {
		return nil, fmt.Errorf("opening OS image: %w", err)
	}
	src.stream = stream
	if !noBmap && img.BmapURL != "" {
		candidate, derr := osCachedBmapPath(deviceKey, version, storage)
		if derr != nil {
			installNote(os.Stdout, "cannot resolve block-map cache path (%v); flashing the full image.", derr)
		} else if derr := downloadBmap(img.BmapURL, candidate); derr != nil {
			installNote(os.Stdout, "could not fetch block map (%v); flashing the full image.", derr)
		} else if parsed, perr := parseBmap(readFileOrNil(candidate)); perr != nil {
			installNote(os.Stdout, "block map unusable (%v); flashing the full image.", perr)
		} else if stream.uncompressedSize > 0 && parsed.ImageSize != stream.uncompressedSize {
			installNote(os.Stdout, "block map is for a %d-byte image but this image is %d bytes; flashing the full image.", parsed.ImageSize, stream.uncompressedSize)
		} else {
			src.bmapPath = candidate
			src.imageSize = parsed.ImageSize
		}
	}
	return src, nil
}

// cachedBmapFor returns the block map cached at bmapPath when it parses and is
// for an image the size of the seekable image at zstPath, else nil.
func cachedBmapFor(bmapPath, zstPath string) *Bmap {
	b, err := parseBmap(readFileOrNil(bmapPath))
	if err != nil {
		return nil
	}
	si, err := openSeekableZstd(zstPath)
	if err != nil {
		return nil
	}
	defer si.Close()
	if si.Size() != b.ImageSize {
		return nil
	}
	return b
}

// pickManifestVersion presents an interactive picker for available versions in a
// device manifest, sorted newest-first using semantic version comparison. It
// marks "latest" and "nightly" versions in the picker description.
// This is shared by both os install and os download flows.
func pickManifestVersion(title string, manifest *deviceManifest) (string, error) {
	if manifest == nil || len(manifest.Versions) == 0 {
		return "", fmt.Errorf("no versions available")
	}

	var versionKeys []string
	for v := range manifest.Versions {
		versionKeys = append(versionKeys, v)
	}
	sort.Slice(versionKeys, func(i, j int) bool {
		return version.CompareVersions(versionKeys[i], versionKeys[j]) > 0
	})

	var items []tui.PickerItem
	for _, v := range versionKeys {
		ver := manifest.Versions[v]
		desc := ""
		if ver.IsLatest {
			desc = "latest"
		} else if ver.IsNightly {
			desc = "nightly"
		}
		items = append(items, tui.PickerItem{
			Name:        v,
			Description: desc,
			Value:       v,
		})
	}

	fmt.Println()
	return pickFromItems(title, items)
}

const externalDrivePickerRefreshInterval = 2 * time.Second

func pickExternalDrive(ctx context.Context) (drive, error) {
	if err := requireInstallChoice("choosing a drive", "pass --drive (list them with 'wendy os list-drives')"); err != nil {
		return drive{}, err
	}
	item, err := pickRefreshingItem(ctx, "Select target drive", externalDrivePickerRefreshInterval, func(context.Context) ([]tui.PickerItem, error) {
		drives, err := listExternalDrives()
		if err != nil {
			return nil, fmt.Errorf("listing drives: %w", err)
		}
		return externalDrivePickerItems(drives), nil
	})
	if err != nil {
		return drive{}, err
	}
	selected, ok := item.Value.(drive)
	if !ok {
		return drive{}, fmt.Errorf("invalid drive selection")
	}
	return selected, nil
}

func externalDrivePickerItems(drives []drive) []tui.PickerItem {
	items := make([]tui.PickerItem, 0, len(drives))
	for _, d := range drives {
		desc := d.DevicePath
		if d.Size != "" {
			desc += "  " + d.Size
		}
		items = append(items, tui.PickerItem{
			Name:        d.Name,
			Description: desc,
			DedupKey:    d.DevicePath,
			Value:       d,
		})
	}
	return items
}

func throttledProgress(p *tea.Program, minInterval time.Duration) func(written, total int64) {
	var lastNanos atomic.Int64
	return func(written, total int64) {
		if total <= 0 {
			return
		}
		now := time.Now()
		prev := lastNanos.Load()
		if now.UnixNano()-prev < minInterval.Nanoseconds() {
			return
		}
		if !lastNanos.CompareAndSwap(prev, now.UnixNano()) {
			return
		}
		p.Send(tui.ProgressUpdateMsg{
			Percent: float64(written) / float64(total),
			Written: written,
			Total:   total,
		})
	}
}

const parallelDownloadWorkers = 8

// downloadChunk fetches the byte range [start, end] from url, writes it to dst
// at the correct offset via WriteAt, and atomically increments *downloaded.
// A dropped or stalled connection resumes from the last byte written.
func downloadChunk(client *http.Client, url string, start, end int64, dst *os.File, downloaded *int64, total int64, sendProgress func(int64, int64)) error {
	return downloadChunkContext(context.Background(), client, url, start, end, dst, downloaded, total, sendProgress)
}

func downloadChunkContext(ctx context.Context, client *http.Client, url string, start, end int64, dst *os.File, downloaded *int64, total int64, sendProgress func(int64, int64)) error {
	last := start
	err := fetchResumable(ctx, client, url, dst, start, end, total, func(offset, _ int64) {
		sendProgress(atomic.AddInt64(downloaded, offset-last), total)
		last = offset
	})
	if err != nil {
		return fmt.Errorf("range %d-%d: %w", start, end, err)
	}
	return nil
}

// downloadParallel downloads url into dst using parallelDownloadWorkers concurrent
// range requests. dst must already be truncated to contentLength bytes. The
// first failing range stops the others, and its error is the one returned.
func downloadParallel(client *http.Client, url string, contentLength int64, dst *os.File, sendProgress func(int64, int64)) error {
	return downloadParallelContext(context.Background(), client, url, contentLength, dst, sendProgress)
}

func downloadParallelContext(ctx context.Context, client *http.Client, url string, contentLength int64, dst *os.File, sendProgress func(int64, int64)) error {
	chunkSize := (contentLength + parallelDownloadWorkers - 1) / parallelDownloadWorkers

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	var downloaded int64

	for i := 0; i < parallelDownloadWorkers; i++ {
		start := int64(i) * chunkSize
		if start >= contentLength {
			break
		}
		end := start + chunkSize - 1
		if end >= contentLength {
			end = contentLength - 1
		}

		wg.Add(1)
		go func(start, end int64) {
			defer wg.Done()
			if err := downloadChunkContext(ctx, client, url, start, end, dst, &downloaded, contentLength, sendProgress); err != nil {
				cancel(err) // the first cause sticks
			}
		}(start, end)
	}

	wg.Wait()
	return context.Cause(ctx)
}

// probeRangeSupport issues a HEAD request to check whether the server
// supports HTTP range requests. Returns the content length and true on
// success. Falls back to img.ImageSize if Content-Length is absent.
// Returns 0, false if ranges are unsupported or content length is unknown.
// A false result only costs parallelism: the single-stream download still
// resumes, using its own GET responses as the range probe.
func probeRangeSupport(client *http.Client, img *imageInfo) (contentLength int64, ok bool) {
	return probeRangeSupportContext(context.Background(), client, img)
}

func probeRangeSupportContext(ctx context.Context, client *http.Client, img *imageInfo) (contentLength int64, ok bool) {
	ctx, cancel := context.WithTimeout(ctx, imageDownloadPolicy.idleTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, img.DownloadURL, nil)
	if err != nil {
		return 0, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, false
	}
	// Rejects both absent header and RFC 7233 "Accept-Ranges: none".
	if resp.Header.Get("Accept-Ranges") != "bytes" {
		return 0, false
	}
	cl := resp.ContentLength
	if cl <= 0 && img.ImageSize > 0 {
		cl = img.ImageSize
	}
	if cl <= 0 {
		return 0, false
	}
	return cl, true
}

// downloadImage downloads an OS image to a temp file behind a standalone
// progress-bar TUI. Prefer downloadImageInto when embedding the download inside
// another progress UI (it takes a plain byte callback and owns no TUI).
func downloadImage(img *imageInfo) (string, error) {
	return downloadImageWithProgress(context.Background(), img, tui.NewProgress("Downloading WendyOS "+img.Version).Transient())
}

// downloadedDetail is the downloaded file's size for its ✓ line, or "".
func downloadedDetail(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return "· " + tui.FormatBytes(info.Size())
}

func downloadImageContext(ctx context.Context, img *imageInfo, opts ...tea.ProgramOption) (string, error) {
	return downloadImageWithProgress(ctx, img, tui.NewProgress(fmt.Sprintf("Downloading %s...", img.Version)), opts...)
}

func downloadImageWithProgress(ctx context.Context, img *imageInfo, prog tui.ProgressModel, opts ...tea.ProgramOption) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// JSON and headless invocations cannot open /dev/tty. Keep cancellation,
	// transfer retries and partial-file cleanup in the shared downloader.
	if jsonOutput || !isInteractiveTerminal() {
		return downloadImageIntoContext(ctx, img, nil)
	}
	downloadCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	p := tui.NewProgressProgram(prog, append([]tea.ProgramOption{tea.WithContext(downloadCtx)}, opts...)...)
	sendProgress := throttledProgress(p, 33*time.Millisecond)

	type result struct {
		path string
		err  error
	}
	resC := make(chan result, 1)
	go func() {
		path, err := downloadImageIntoContext(downloadCtx, img, sendProgress)
		resC <- result{path, err}
		p.Send(tui.ProgressDoneMsg{Err: err})
	}()

	model, runErr := tui.RunProgram(p)
	var uiErr error
	if err := ctx.Err(); err != nil {
		uiErr = err
	} else if runErr != nil {
		uiErr = fmt.Errorf("progress TUI: %w", runErr)
	} else if progress, ok := model.(tui.ProgressModel); ok {
		uiErr = progress.Err()
	}
	if uiErr != nil {
		// q, Ctrl-C and a failed TUI must stop network workers before waiting
		// for their result, including a response body that has stopped sending.
		cancel()
		if r := <-resC; r.path != "" {
			os.Remove(r.path)
		}
		return "", uiErr
	}
	r := <-resC
	return r.path, r.err
}

// downloadImageInto downloads img to a temp file in the OS cache directory,
// reporting progress via onProgress(downloaded, total). It runs synchronously
// and owns no TUI, so callers can drive their own progress display (or pass a
// nil-effect callback). On any error it removes the partial file. If the server
// supports HTTP range requests it downloads in parallel across
// parallelDownloadWorkers connections; otherwise it streams sequentially.
// Either way a dropped or stalled connection resumes rather than restarting.
func downloadImageInto(img *imageInfo, onProgress func(downloaded, total int64)) (string, error) {
	return downloadImageIntoContext(context.Background(), img, onProgress)
}

func downloadImageIntoContext(ctx context.Context, img *imageInfo, onProgress func(downloaded, total int64)) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if onProgress == nil {
		onProgress = func(int64, int64) {}
	}

	// Write directly into the OS cache directory so we never land in /tmp
	// (which is often a size-limited tmpfs on Linux).
	cacheDir, err := osCacheDir()
	if err != nil {
		return "", fmt.Errorf("resolving cache dir: %w", err)
	}
	tmpFile, err := os.CreateTemp(cacheDir, "wendyos-*.img")
	if err != nil {
		return "", fmt.Errorf("creating temp file: %w", err)
	}

	dlErr := downloadToFile(ctx, img, tmpFile, onProgress)
	if dlErr == nil {
		dlErr = ctx.Err()
	}
	if dlErr != nil {
		tmpFile.Close()
		os.Remove(tmpFile.Name())
		return "", dlErr
	}
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpFile.Name())
		return "", err
	}
	return tmpFile.Name(), nil
}

// downloadToFile downloads img.DownloadURL into the empty file dst: across
// parallel ranges when a HEAD shows range support, else on one stream. A
// server that advertises ranges but then ignores them gets the single stream.
func downloadToFile(ctx context.Context, img *imageInfo, dst *os.File, onProgress func(downloaded, total int64)) error {
	// No Timeout: a large image on a slow link legitimately takes hours.
	// Every request is bounded by imageDownloadPolicy.idleTimeout instead.
	client := &http.Client{}
	if contentLength, ok := probeRangeSupportContext(ctx, client, img); ok && ctx.Err() == nil {
		if err := dst.Truncate(contentLength); err != nil {
			return fmt.Errorf("pre-allocating: %w", err)
		}
		err := downloadParallelContext(ctx, client, img.DownloadURL, contentLength, dst, onProgress)
		if !errors.Is(err, errRangesUnsupported) {
			return err
		}
		if err := dst.Truncate(0); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return downloadSequentialContext(ctx, client, img, dst, onProgress)
}

// downloadSequential streams img into dst over a single connection, reporting
// progress via onProgress. Used when the server does not support range
// requests, or a HEAD probe could not tell; after a dropped connection it
// still resumes with a Range request, and restarts if the server ignores it.
func downloadSequential(client *http.Client, img *imageInfo, dst *os.File, onProgress func(downloaded, total int64)) error {
	return downloadSequentialContext(context.Background(), client, img, dst, onProgress)
}

func downloadSequentialContext(ctx context.Context, client *http.Client, img *imageInfo, dst *os.File, onProgress func(downloaded, total int64)) error {
	return fetchResumable(ctx, client, img.DownloadURL, dst, 0, -1, -1, func(downloaded, total int64) {
		if img.ImageSize > 0 {
			total = img.ImageSize
		}
		onProgress(downloaded, total)
	})
}

func osCacheDir() (string, error) {
	base, err := config.CacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "os-images")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("creating OS cache directory: %w", err)
	}
	return dir, nil
}

// readFileOrNil reads path, returning nil on error (used for best-effort bmap
// validation where failure just disables the bmap fast path).
func readFileOrNil(path string) []byte {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return data
}

// osCachedPath builds a cache file path for deviceKey+version, keyed by the
// storage variant ("sd"/"nvme") when one is given so an SD image and an NVMe
// image of the same device+version never share one file. ext includes the dot
// (e.g. ".img", ".zip", ".bmap", ".img.zst"). Inputs are sanitized to prevent
// path traversal from the user-supplied --version flag and the storage key.
func osCachedPath(deviceKey, version, storage, ext string) (string, error) {
	safeDevice := filepath.Base(deviceKey)
	safeVersion := filepath.Base(version)
	if safeDevice != deviceKey || safeVersion != version ||
		strings.Contains(deviceKey, "..") || strings.Contains(version, "..") {
		return "", fmt.Errorf("invalid device key or version: %q / %q", deviceKey, version)
	}
	if storage != "" {
		safeStorage := filepath.Base(storage)
		if safeStorage != storage || strings.Contains(storage, "..") {
			return "", fmt.Errorf("invalid storage key: %q", storage)
		}
	}

	dir, err := osCacheDir()
	if err != nil {
		return "", err
	}
	name := safeVersion
	if storage != "" {
		name = fmt.Sprintf("%s-%s", safeVersion, storage)
	}
	return filepath.Join(dir, fmt.Sprintf("%s-%s%s", safeDevice, name, ext)), nil
}

func osCachedImagePath(deviceKey, version, storage string) (string, error) {
	return osCachedPath(deviceKey, version, storage, ".img")
}

func osCachedZipPath(deviceKey, version, storage string) (string, error) {
	return osCachedPath(deviceKey, version, storage, ".zip")
}

func osCachedBmapPath(deviceKey, version, storage string) (string, error) {
	return osCachedPath(deviceKey, version, storage, ".bmap")
}

// manifestStorage picks the manifest storage key ("sd"/"nvme") for a target
// drive, honoring an explicit override.
//
// A real NVMe controller is unambiguous → nvme. A USB-attached drive is harder:
// an SD card in a USB reader and an NVMe SSD in a USB enclosure both enumerate
// as USB on every platform (the StorageType enum has no SD value), so bus type
// alone can't tell them apart. We disambiguate with mediaFixed — positive
// evidence from the platform lister that the media is fixed, solid-state (an
// SSD), not removable (an SD card / thumb drive). An SSD in a USB enclosure is
// bound for the device's NVMe slot, so when the device also publishes an NVMe
// variant we pick it. Without that evidence we fall back to what the manifest
// publishes via defaultManifestStorage: the SD image when the device ships one
// (Raspberry Pi), else the NVMe image (a Jetson SSD enclosure), else legacy/sd.
// Unknown buses (built-in card readers) → sd. Pass --storage to override.
func manifestStorage(v deviceVersion, st StorageType, mediaFixed bool, override string) string {
	switch override {
	case "nvme", "sd":
		return override
	}
	switch st {
	case StorageNVMe:
		return "nvme"
	case StorageUSB:
		// Fixed, solid-state media behind a USB bridge is an SSD headed for the
		// NVMe slot, not an SD card in a reader. Prefer nvme when the device
		// actually publishes that variant.
		if mediaFixed && v.NVMEPath != "" {
			return "nvme"
		}
		return defaultManifestStorage(v)
	default:
		return "sd"
	}
}

// supportedInstallMode reports whether a version's artifact is one this build
// can write: an unknown mode means it is not a writable disk image.
func supportedInstallMode(mode string) bool {
	return mode == "" || mode == "recovery"
}

// checkInstallMode rejects a version this build cannot install. It runs before
// anything is elevated, confirmed or enrolled, so nothing is left behind.
func checkInstallMode(version, mode string) error {
	if supportedInstallMode(mode) {
		return nil
	}
	return fmt.Errorf("version %s installs in %q mode, which this version of wendy cannot perform; update wendy",
		version, mode)
}

// storageChoiceAmbiguous reports whether the image variant for a USB target
// can't be determined from bus and media signals alone, so the caller should
// ask the user which slot the drive is for. It is only ambiguous when the bus
// is USB (an SD reader and an SSD enclosure look identical), the platform found
// no positive fixed-media evidence, and the device publishes BOTH variants —
// otherwise there is nothing to choose between.
func storageChoiceAmbiguous(v deviceVersion, st StorageType, mediaFixed bool) bool {
	return st == StorageUSB && !mediaFixed && v.SDPath != "" && v.NVMEPath != ""
}

// defaultManifestStorage returns the device's natural removable image variant
// based on which artifacts the manifest version publishes: an SD variant when
// present (the common Raspberry Pi case), otherwise an NVMe variant (a Jetson
// NVMe SSD), otherwise "sd" so resolveTriple falls back to the legacy image.
// Used when there is no target-drive protocol to consult (wendy os download)
// and as the ambiguous-USB tiebreaker for manifestStorage.
func defaultManifestStorage(v deviceVersion) string {
	switch {
	case v.SDPath != "":
		return "sd"
	case v.NVMEPath != "":
		return "nvme"
	default:
		return "sd"
	}
}

func osCachedZstPath(deviceKey, version, storage string) (string, error) {
	return osCachedPath(deviceKey, version, storage, ".img.zst")
}

// downloadOSImage is downloadImage, the download behind resolveSeekableZst and
// resolveOSImage; a variable so tests can download without its progress TUI.
var downloadOSImage = downloadImage

// resolveSeekableZst downloads (or cache-hits) the seekable .img.zst for
// deviceKey+version from zstURL, returning the cached path. Reuses downloadImage
// (streams to a temp file with progress) then renames into the cache. checksum
// is the manifest's checksum for that file, or "" when it publishes none: both
// a cached file and a download are used only when they match it.
func resolveSeekableZst(deviceKey, version, storage, zstURL, checksum string) (string, error) {
	cached, err := osCachedZstPath(deviceKey, version, storage)
	if err != nil {
		return "", err
	}
	if cachedImageUsable(cached, checksum) {
		installDone(os.Stdout, "Image ready", "(cached)")
		return cached, nil
	}
	downloadPath, err := downloadOSImage(&imageInfo{DownloadURL: zstURL, Version: version})
	if err != nil {
		return "", fmt.Errorf("downloading seekable image: %w", err)
	}
	if err := verifyDownloadedImage(downloadPath, checksum); err != nil {
		return "", err
	}
	if err := moveToImageCache(downloadPath, cached, checksum); err != nil {
		return "", fmt.Errorf("caching seekable image: %w", err)
	}
	installDone(os.Stdout, "Image downloaded", downloadedDetail(cached))
	return cached, nil
}

type zipReadCloser struct {
	archive *zip.ReadCloser
	entry   io.ReadCloser
}

func (z *zipReadCloser) Read(p []byte) (int, error) { return z.entry.Read(p) }

func (z *zipReadCloser) Close() error {
	err := z.entry.Close()
	if err2 := z.archive.Close(); err == nil {
		err = err2
	}
	return err
}

// streamZipImageEntry opens a zip archive and returns a streaming reader over
// the first .img, .raw, .wic, or .sdimg entry it finds. The zip directory
// stores an exact 64-bit uncompressed size, so the stream carries it for
// byte-accurate progress. The caller must Close the returned reader.
func streamZipImageEntry(zipPath string) (*imageStream, error) {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, fmt.Errorf("opening zip: %w", err)
	}

	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(f.Name))
		// .sdimg is the disk image older Raspberry Pi releases shipped.
		if ext != ".img" && ext != ".raw" && ext != ".wic" && ext != ".sdimg" {
			continue
		}

		rc, err := f.Open()
		if err != nil {
			r.Close()
			return nil, fmt.Errorf("opening %s in zip: %w", f.Name, err)
		}

		size := int64(f.UncompressedSize64)
		if size == 0 {
			size = f.FileInfo().Size()
		}
		if size == 0 {
			rc.Close()
			r.Close()
			return nil, fmt.Errorf("zip entry %s has unknown uncompressed size", f.Name)
		}

		return &imageStream{
			ReadCloser:       &zipReadCloser{archive: r, entry: rc},
			uncompressedSize: size,
		}, nil
	}

	r.Close()
	return nil, fmt.Errorf("no .img, .raw, .wic, or .sdimg file found in zip archive")
}

func resolveOSImage(deviceKey string, img *imageInfo) (string, error) {
	isZip := strings.HasSuffix(strings.ToLower(img.DownloadURL), ".zip")

	// Legacy .img cache hit (backward compat with pre-streaming caches).
	imgCached, err := osCachedImagePath(deviceKey, img.Version, img.Storage)
	if err != nil {
		return "", err
	}
	if cachedImageUsable(imgCached, img.Checksum) {
		installDone(os.Stdout, "Image ready", "(cached)")
		return imgCached, nil
	}

	if isZip {
		// Zip cache hit.
		zipCached, zipErr := osCachedZipPath(deviceKey, img.Version, img.Storage)
		if zipErr != nil {
			return "", zipErr
		}
		if cachedImageUsable(zipCached, img.Checksum) {
			installDone(os.Stdout, "Image ready", "(cached)")
			return zipCached, nil
		}
		// Cache miss: download zip, rename to zip cache path.
		downloadPath, dlErr := downloadOSImage(img)
		if dlErr != nil {
			return "", fmt.Errorf("downloading image: %w", dlErr)
		}
		if err := verifyDownloadedImage(downloadPath, img.Checksum); err != nil {
			return "", err
		}
		if renameErr := moveToImageCache(downloadPath, zipCached, img.Checksum); renameErr != nil {
			return "", fmt.Errorf("caching image: %w", renameErr)
		}
		installDone(os.Stdout, "Image downloaded", downloadedDetail(zipCached))
		return zipCached, nil
	}

	// Non-zip URL: download img directly and cache as .img.
	downloadPath, err := downloadOSImage(img)
	if err != nil {
		return "", fmt.Errorf("downloading image: %w", err)
	}
	if err := verifyDownloadedImage(downloadPath, img.Checksum); err != nil {
		return "", err
	}
	if err := moveToImageCache(downloadPath, imgCached, img.Checksum); err != nil {
		return "", fmt.Errorf("caching image: %w", err)
	}
	installDone(os.Stdout, "Image downloaded", downloadedDetail(imgCached))
	return imgCached, nil
}

// imageStream couples a streaming image reader with the size information
// available for driving a progress bar. Exactly one of two progress modes
// applies: when uncompressedSize is non-zero it is exact and the bar tracks
// decompressed bytes written; otherwise compressedRead/compressedSize track
// how much of the compressed source has been consumed.
type imageStream struct {
	io.ReadCloser
	// uncompressedSize is the exact decompressed byte count, or 0 when the
	// source cannot report one reliably.
	uncompressedSize int64
	// compressedRead reports compressed source bytes consumed so far.
	// nil when uncompressedSize is known.
	compressedRead func() int64
	// compressedSize is the total compressed source size in bytes.
	compressedSize int64
	// sourcePath is the compressed file on disk; set when uncompressedSize
	// can be determined by measureUncompressedSize.
	sourcePath string
}

// measureUncompressedSize determines the exact decompressed size by
// decompressing the source once and counting the bytes, then records it in a
// sidecar file so later flashes of the same image skip the pass. No-op when
// the size is already known or the source is not measurable. progress
// receives (compressedBytesRead, compressedTotal).
func (s *imageStream) measureUncompressedSize(progress func(read, total int64)) error {
	if s.uncompressedSize > 0 || s.sourcePath == "" {
		return nil
	}
	size, err := measureGzipImage(s.sourcePath, progress)
	if err != nil {
		return err
	}
	s.uncompressedSize = size
	writeImageSizeSidecar(s.sourcePath, s.compressedSize, size)
	return nil
}

// measureGzipImage decompresses the gzip file at path, discarding the bytes,
// and returns the exact decompressed size. This is the only reliable way to
// size a gzip stream: the ISIZE trailer is truncated mod 2^32, and the
// compressed-consumption fraction is wildly nonlinear for zero-heavy disk
// images. The pass is CPU-bound and costs a few tens of seconds for a
// multi-GiB image, against minutes of disk writing.
func measureGzipImage(path string, progress func(read, total int64)) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("opening gzip image: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat gzip image: %w", err)
	}

	cr := &countingReader{r: f}
	gr, err := gzip.NewReader(cr)
	if err != nil {
		return 0, fmt.Errorf("creating gzip reader: %w", err)
	}
	defer gr.Close()

	var size int64
	buf := make([]byte, 1<<20)
	for {
		n, readErr := gr.Read(buf)
		size += int64(n)
		if progress != nil && n > 0 {
			progress(cr.n.Load(), info.Size())
		}
		if readErr == io.EOF {
			return size, nil
		}
		if readErr != nil {
			return 0, fmt.Errorf("decompressing image: %w", readErr)
		}
	}
}

// measureImageWithProgress runs stream.measureUncompressedSize behind a
// progress bar tracking compressed bytes read. Returns context.Canceled when
// the user quits the bar.
func measureImageWithProgress(stream *imageStream) error {
	const title = "Determining image size (one-time per image)"
	measureErr, uiErr := runProgress(title, tui.NewProgress(title+"..."), func(send func(tui.ProgressUpdateMsg)) error {
		last := time.Time{}
		return stream.measureUncompressedSize(func(read, total int64) {
			if time.Since(last) < 33*time.Millisecond && read < total {
				return
			}
			last = time.Now()
			var pct float64
			if total > 0 {
				pct = float64(read) / float64(total)
			}
			send(tui.ProgressUpdateMsg{Percent: pct, Written: read, Total: total})
		})
	})
	if uiErr != nil {
		return uiErr
	}
	return measureErr
}

// imageSizeSidecar caches a measured decompressed size next to the compressed
// image, keyed to the compressed size so a replaced file invalidates it.
type imageSizeSidecar struct {
	CompressedSize   int64 `json:"compressed_size"`
	UncompressedSize int64 `json:"uncompressed_size"`
}

func imageSizeSidecarPath(imagePath string) string { return imagePath + ".size" }

// readImageSizeSidecar returns the cached decompressed size for imagePath,
// or 0 when no valid sidecar exists for the given compressed size.
func readImageSizeSidecar(imagePath string, compressedSize int64) int64 {
	data, err := os.ReadFile(imageSizeSidecarPath(imagePath))
	if err != nil {
		return 0
	}
	var sc imageSizeSidecar
	if json.Unmarshal(data, &sc) != nil || sc.CompressedSize != compressedSize || sc.UncompressedSize <= 0 {
		return 0
	}
	return sc.UncompressedSize
}

// writeImageSizeSidecar persists a measured size. Best-effort: a failure just
// means the next flash measures again.
func writeImageSizeSidecar(imagePath string, compressedSize, uncompressedSize int64) {
	data, err := json.Marshal(imageSizeSidecar{
		CompressedSize:   compressedSize,
		UncompressedSize: uncompressedSize,
	})
	if err != nil {
		return
	}
	_ = os.WriteFile(imageSizeSidecarPath(imagePath), data, 0o644)
}

// writeProgressMsg converts dd's running byte count into a progress update.
// Returns false when the stream carries no usable size information.
func (s *imageStream) writeProgressMsg(written int64) (tui.ProgressUpdateMsg, bool) {
	switch {
	case s.uncompressedSize > 0:
		return tui.ProgressUpdateMsg{
			Percent: float64(written) / float64(s.uncompressedSize),
			Written: written,
			Total:   s.uncompressedSize,
		}, true
	case s.compressedRead != nil && s.compressedSize > 0:
		// Decompression is demand-driven by dd's reads, so the fraction of
		// compressed input consumed tracks write completion. Total stays 0:
		// the decompressed size is unknown and must not be guessed at.
		return tui.ProgressUpdateMsg{
			Percent: float64(s.compressedRead()) / float64(s.compressedSize),
			Written: written,
		}, true
	default:
		return tui.ProgressUpdateMsg{}, false
	}
}

// countingReader counts bytes read through it. The count is read from a
// progress goroutine while Read is called from the dd-feeding goroutine,
// hence the atomic.
type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// gzipReadCloser wraps a gzip.Reader so that closing it also closes the
// underlying file, matching the io.ReadCloser contract.
type gzipReadCloser struct {
	gz *gzip.Reader
	f  *os.File
}

func (g *gzipReadCloser) Read(p []byte) (int, error) { return g.gz.Read(p) }
func (g *gzipReadCloser) Close() error {
	err := g.gz.Close()
	if err2 := g.f.Close(); err == nil {
		err = err2
	}
	return err
}

// streamGzipImage opens a gzip-compressed image file and returns a streaming
// reader over the decompressed bytes. The gzip format cannot report the
// uncompressed size of large images — its ISIZE trailer is stored mod 2^32,
// so a 19.2 GiB image reports 3.2 GiB and the progress bar overshoots its
// total. The exact size comes from a sidecar written by a previous
// measureUncompressedSize pass when available; otherwise it is 0 and the
// caller should measure (or fall back to compressed-consumption progress).
func streamGzipImage(path string) (*imageStream, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening gzip image: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("stat gzip image: %w", err)
	}

	cr := &countingReader{r: f}
	gr, err := gzip.NewReader(cr)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("creating gzip reader: %w", err)
	}
	return &imageStream{
		ReadCloser:       &gzipReadCloser{gz: gr, f: f},
		uncompressedSize: readImageSizeSidecar(path, info.Size()),
		compressedRead:   cr.n.Load,
		compressedSize:   info.Size(),
		sourcePath:       path,
	}, nil
}

// isGzipFile returns true when path begins with the gzip magic bytes (0x1f 0x8b).
// Used to detect compressed images regardless of file extension — GCS images
// are sometimes served as .img.gz but cached under the .img extension.
func isGzipFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [2]byte
	_, err = io.ReadFull(f, magic[:])
	return err == nil && magic[0] == 0x1f && magic[1] == 0x8b
}

// VM downloads and content-addressed cache entries have extensionless format
// names (.img/.image). Identify ZIP containers by their signature as well.
func isZipFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	return string(magic[:]) == "PK\x03\x04" || string(magic[:]) == "PK\x05\x06" || string(magic[:]) == "PK\x07\x08"
}

// openOSImageStream resolves the cached file for deviceKey+img, then returns
// a streaming reader over the image bytes. The caller must Close it.
func openOSImageStream(deviceKey string, img *imageInfo) (*imageStream, error) {
	cachePath, err := resolveOSImage(deviceKey, img)
	if err != nil {
		return nil, err
	}
	return openLocalImageStream(cachePath)
}

// openLocalImageStream opens an arbitrary local file for streaming.
// ZIP, gzip and zstd are detected by content, independently of cache filenames.
// ZIP archives yield their first image entry; other files are raw disk images.
func openLocalImageStream(imagePath string) (*imageStream, error) {
	if strings.HasSuffix(strings.ToLower(imagePath), ".zip") || isZipFile(imagePath) {
		return streamZipImageEntry(imagePath)
	}
	if isGzipFile(imagePath) {
		return streamGzipImage(imagePath)
	}
	if isZstdFile(imagePath) {
		return streamZstdImage(imagePath)
	}
	return openRawImageStream(imagePath)
}

// openRawImageStream opens an uncompressed image file; its size on disk is
// the exact byte count that will be written.
func openRawImageStream(path string) (*imageStream, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening image: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("stat image: %w", err)
	}
	return &imageStream{ReadCloser: f, uncompressedSize: info.Size()}, nil
}

// wifiCLIOptions captures the WiFi-related flags coming from cobra so they
// can be threaded through as a single value.
type wifiCLIOptions struct {
	SSID     string   // --wifi-ssid shortcut
	Password string   // --wifi-password (only valid with --wifi-ssid)
	Entries  []string // --wifi, repeatable
	NoWifi   bool     // --no-wifi
	// RequireChoice makes an unanswered Wi-Fi question an error without a
	// terminal; only callers with Wi-Fi flags to point at set it.
	RequireChoice bool
	// MaxNetworks is the most networks the board takes; 0 means no limit.
	MaxNetworks int
}

// liteMaxWiFiNetworks is how many Wi-Fi networks a Wendy Lite board takes.
const liteMaxWiFiNetworks = 1

// tooManyWiFiNetworks is the error for a board that takes max networks.
func tooManyWiFiNetworks(max int) error {
	if max == 1 {
		return usageErrorf("this board supports one Wi-Fi network: pass a single network")
	}
	return usageErrorf("this board supports at most %d Wi-Fi networks: pass no more than %d", max, max)
}

// chosen reports whether a flag settles first-boot Wi-Fi.
func (o wifiCLIOptions) chosen() bool {
	return o.NoWifi || o.SSID != "" || len(o.Entries) > 0
}

// installAsksWiFi reports whether installing --device-type deviceType asks for
// first-boot Wi-Fi; an empty type is picked interactively.
func installAsksWiFi(deviceType string) bool {
	switch deviceType {
	case "", linuxDesktopValue, headlessMacValue:
		return false
	}
	return !isESP32Target(deviceType)
}

// isESP32Target reports whether deviceType names an ESP32 target, which
// --device-type does not install.
func isESP32Target(deviceType string) bool {
	switch deviceType {
	case "esp32-c5", "esp32-c6", "esp32-c61", "esp32-p4", "esp32-s3":
		return true
	}
	return false
}

// errWiFiUndecided is returned when nobody chose Wi-Fi for first boot and no
// terminal can ask, so the board would otherwise boot unreachable over Wi-Fi.
var errWiFiUndecided = errors.New("no Wi-Fi choice for first boot and no terminal to ask: pass --wifi ssid=<name>,password=<pw> (or --wifi-ssid/--wifi-password), or --no-wifi to skip")

// Wi-Fi hooks used by resolveWiFiCredentialsList; stubbed in tests.
var (
	wifiKeychainPassword = lookupKeychainPassword
	confirmWifiSetup     = func() (bool, error) {
		return tui.ConfirmDefaultYes("Set up WiFi on first boot?")
	}
	promptWifiShortcutPassword = func(ssid string) (string, error) {
		return tui.PromptPassword(fmt.Sprintf("WiFi password for %s", ssid), "(leave empty for open network)", nil)
	}
)

// validateWiFiFlags rejects contradictory Wi-Fi flags and malformed --wifi
// entries. It needs no terminal, so it runs before anything else.
func validateWiFiFlags(opts wifiCLIOptions) error {
	if opts.NoWifi && (opts.SSID != "" || opts.Password != "" || len(opts.Entries) > 0) {
		return usageErrorf("--no-wifi cannot be combined with --wifi, --wifi-ssid or --wifi-password")
	}
	if opts.Password != "" && opts.SSID == "" {
		return usageErrorf("--wifi-password requires --wifi-ssid")
	}
	for i, raw := range opts.Entries {
		if _, err := parseWiFiEntry(raw); err != nil {
			return markUsage(wifiEntryError(i, raw, err))
		}
	}
	return nil
}

// wifiEntryError names a bad --wifi entry by position and SSID, never by its
// text: the entry can hold a password.
func wifiEntryError(i int, raw string, err error) error {
	for _, kv := range splitEscaped(raw, ',') {
		k, v, _ := strings.Cut(kv, "=")
		if strings.EqualFold(strings.TrimSpace(k), "ssid") && strings.TrimSpace(v) != "" {
			return fmt.Errorf("invalid --wifi entry %d (ssid %q): %w", i+1, strings.TrimSpace(v), err)
		}
	}
	return fmt.Errorf("invalid --wifi entry %d: %w", i+1, err)
}

// resolveWiFiCredentialsList returns the networks to seed: from flags, else asked.
// With RequireChoice, nil always means none was chosen, never that nobody asked.
func resolveWiFiCredentialsList(opts wifiCLIOptions) ([]wendyconf.WifiCredential, error) {
	if err := validateWiFiFlags(opts); err != nil {
		return nil, err
	}
	if opts.NoWifi {
		return nil, nil
	}

	var creds []wendyconf.WifiCredential

	// --wifi (repeatable) first so priorities stay in the order the user typed.
	for i, raw := range opts.Entries {
		c, err := parseWiFiEntry(raw)
		if err != nil {
			return nil, wifiEntryError(i, raw, err)
		}
		creds = append(creds, c)
	}

	// --wifi-ssid shortcut folds into a single trailing entry.
	if opts.SSID != "" {
		c := wendyconf.WifiCredential{SSID: opts.SSID, Password: opts.Password}
		if c.Password == "" {
			if pw, kerr := wifiKeychainPassword(c.SSID); kerr == nil && pw != "" {
				c.Password = pw
			} else if isInteractiveTerminal() {
				pw, perr := promptWifiShortcutPassword(c.SSID)
				if perr != nil {
					if errors.Is(perr, tui.ErrCancelled) {
						return nil, ErrUserCancelled
					}
					return nil, fmt.Errorf("reading WiFi password: %w", perr)
				}
				c.Password = pw
			} else {
				// An open network must be asked for, not inferred from a missing password.
				return nil, usageErrorf("no password for Wi-Fi %q: pass --wifi-password, or %s for an open network", c.SSID, openWiFiFlag(c.SSID))
			}
		}
		creds = append(creds, c)
	}

	if opts.MaxNetworks > 0 && len(creds) > opts.MaxNetworks {
		return nil, tooManyWiFiNetworks(opts.MaxNetworks)
	}
	if len(creds) > 0 {
		return creds, nil
	}
	if !isInteractiveTerminal() {
		if opts.RequireChoice {
			return nil, markUsage(errWiFiUndecided)
		}
		return nil, nil
	}

	// Interactive path: Y/N → loop until the user declines another network.
	enable, err := confirmWifiSetup()
	if err != nil {
		if errors.Is(err, tui.ErrCancelled) {
			return nil, ErrUserCancelled
		}
		return nil, err
	}
	if !enable {
		return nil, nil
	}

	for {
		c, added, err := promptAddOneCredential(len(creds))
		if err != nil {
			return nil, err
		}
		if !added {
			break
		}
		creds = append(creds, c)
		if opts.MaxNetworks > 0 && len(creds) >= opts.MaxNetworks {
			break
		}

		more, err := tui.Confirm("Add another WiFi network?")
		if err != nil {
			if errors.Is(err, tui.ErrCancelled) {
				return nil, ErrUserCancelled
			}
			return nil, err
		}
		if !more {
			break
		}
	}

	return creds, nil
}

// parseWiFiEntry parses `ssid=X,password=Y,priority=N,hidden=true,security=wpa2`.
// Only `ssid=` is required; commas inside values can be escaped with `\,`.
// Errors never quote the entry: a password with an unescaped comma splits into
// fields that would otherwise be echoed.
func parseWiFiEntry(raw string) (wendyconf.WifiCredential, error) {
	var c wendyconf.WifiCredential
	for i, kv := range splitEscaped(raw, ',') {
		kv = strings.TrimSpace(kv)
		if kv == "" {
			continue
		}
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			return c, fmt.Errorf("field %d is not key=value (escape a comma inside a value as \\,)", i+1)
		}
		k := strings.ToLower(strings.TrimSpace(kv[:eq]))
		v := strings.TrimSpace(kv[eq+1:])
		switch k {
		case "ssid":
			c.SSID = v
		case "password", "pass", "psk":
			c.Password = v
		case "priority":
			n, err := strconv.Atoi(v)
			if err != nil {
				return c, errors.New("priority must be an integer")
			}
			c.Priority = int32(n)
		case "hidden":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return c, errors.New("hidden must be true/false")
			}
			c.Hidden = b
		case "security":
			c.Security = strings.ToLower(v)
		default:
			return c, fmt.Errorf("field %d has an unknown key: use ssid, password, priority, hidden or security, and escape a comma inside a value as \\,", i+1)
		}
	}
	if c.SSID == "" {
		return c, fmt.Errorf("ssid is required")
	}
	return c, nil
}

// openWiFiFlag is the --wifi argument that seeds ssid as an open network, as
// parseWiFiEntry reads it and quoted for a shell; a placeholder if it cannot be.
func openWiFiFlag(ssid string) string {
	entry := "ssid=" + strings.ReplaceAll(ssid, ",", `\,`)
	c, err := parseWiFiEntry(entry)
	if err != nil || c.SSID != ssid || strings.ContainsFunc(ssid, unicode.IsControl) {
		return "--wifi ssid=<name>"
	}
	return "--wifi " + shellQuoteArg(entry)
}

// splitEscaped splits s on sep, honouring `\sep` as a literal separator char.
func splitEscaped(s string, sep byte) []string {
	var out []string
	var cur strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && s[i+1] == sep {
			cur.WriteByte(sep)
			i++
			continue
		}
		if s[i] == sep {
			out = append(out, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(s[i])
	}
	out = append(out, cur.String())
	return out
}

// Interactive hooks used by promptAddOneCredential, declared as package vars
// so unit tests can stub them (same pattern as promptDeviceName below).
var (
	selectWifiNetworkFromScan = selectWifiNetworkStreaming
	confirmManualWifiEntry    = func() (bool, error) {
		return tui.ConfirmDefaultYes("Enter WiFi network details manually?")
	}
	confirmKeychainLookup = func(ssid string) (bool, error) {
		return tui.ConfirmDefaultYes(fmt.Sprintf("Look up password for '%s' from keychain? (macOS will ask for permission)", ssid))
	}
	promptWifiSSID = func() (string, error) {
		return tui.PromptText("WiFi SSID", "", nonEmptyValidator)
	}
	promptWifiPassword = func(ssid string) (string, error) {
		return tui.PromptPassword(fmt.Sprintf("Password for %s", ssid), "(leave empty for open network)", nil)
	}
)

// wifiScanSelection is the outcome of the streaming scan-and-pick step.
type wifiScanSelection struct {
	SSID        string // empty when the user made no selection
	HadNetworks bool   // the scan returned at least one network
	ScanErr     error  // scan failure recorded while the picker was open
}

// selectWifiNetworkStreaming shows cached results while the first scan runs,
// then refreshes the list until the user selects a network or exits.
func selectWifiNetworkStreaming() (wifiScanSelection, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := tui.NewProgram(newLocalWifiPickerModel(ctx))
	finalModel, runErr := tui.RunProgram(p)
	if errors.Is(runErr, tea.ErrInterrupted) {
		return wifiScanSelection{}, ErrUserCancelled
	}
	if runErr != nil {
		return wifiScanSelection{}, fmt.Errorf("scanning WiFi networks: %w", runErr)
	}
	pm, ok := finalModel.(localWifiPickerModel)
	if !ok {
		return wifiScanSelection{}, fmt.Errorf("scanning WiFi networks: unexpected picker model %T", finalModel)
	}
	return pm.result()
}

// promptAddOneCredential runs the local scan + picker + password prompt to
// collect a single WiFi credential. index is the zero-based count of entries
// already collected (used to suggest a descending priority). Returns
// added=false (with nil error) when the user chooses to skip WiFi setup
// after a failed or empty scan (WDY-1474).
func promptAddOneCredential(index int) (c wendyconf.WifiCredential, added bool, err error) {
	defer func() {
		if errors.Is(err, tui.ErrCancelled) {
			err = ErrUserCancelled
		}
	}()

	sel, err := selectWifiNetworkFromScan()
	if err != nil {
		return c, false, err
	}
	c.SSID = sel.SSID

	// No selection and nothing usable was scanned: say why, then let the
	// user choose between manual entry and skipping WiFi setup entirely
	// instead of trapping them in a mandatory SSID prompt (WDY-1474). A
	// deliberate esc while networks are listed falls straight through to
	// the manual prompt, as the picker title advertises.
	if c.SSID == "" && (sel.ScanErr != nil || !sel.HadNetworks) {
		fmt.Println(wifiScanFailureNotice(sel.ScanErr))
		manual, err := confirmManualWifiEntry()
		if err != nil {
			return c, false, err
		}
		if !manual {
			fmt.Println("Skipping WiFi setup. You can configure WiFi later with 'wendy wifi connect' once the device is reachable (e.g. over ethernet or USB).")
			return c, false, nil
		}
	}

	if c.SSID == "" {
		ssid, err := promptWifiSSID()
		if err != nil {
			return c, false, err
		}
		c.SSID = ssid
	}

	if supportsKeychainLookup {
		useKeychain, err := confirmKeychainLookup(c.SSID)
		if err != nil {
			return c, false, err
		}
		if useKeychain {
			if pw, kerr := lookupKeychainPassword(c.SSID); kerr == nil && pw != "" {
				installNote(os.Stdout, "Using saved password from keychain.")
				c.Password = pw
			} else {
				installNote(os.Stdout, "Password not available from keychain.")
			}
		}
	}

	if c.Password == "" {
		pw, err := promptWifiPassword(c.SSID)
		if err != nil {
			return c, false, err
		}
		c.Password = pw
	}

	// First network gets the highest implicit priority; each subsequent one
	// steps down. Users can still override via the non-interactive flags.
	c.Priority = int32(100 - index)
	return c, true, nil
}

func nonEmptyValidator(v string) error {
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("required")
	}
	return nil
}

const maxDeviceNameLen = devicename.MaxLen

func validateDeviceName(name string) error { return devicename.Validate(name) }

func optionalDeviceNameValidator(name string) error {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	return validateDeviceName(name)
}

var promptDeviceName = func(prompt, hint string, validate tui.ValidateFunc) (string, error) {
	return tui.PromptText(prompt, hint, validate)
}

func resolveDeviceName(flagName string, required bool) (string, error) {
	if flagName != "" {
		if err := validateDeviceName(flagName); err != nil {
			return "", fmt.Errorf("--device-name: %w", err)
		}
		return flagName, nil
	}

	if !isInteractiveTerminal() {
		if required {
			return "", errors.New("private ownership requires --device-name to verify the device after first boot")
		}
		return "", nil
	}

	validate := optionalDeviceNameValidator
	hint := fmt.Sprintf("(a-z, 0-9 and hyphens, starts with a letter, 3–%d chars; empty = auto-generate)", maxDeviceNameLen)
	if required {
		validate = validateDeviceName
		hint = "(required to check private ownership after first boot)"
	}
	name, err := promptDeviceName("Device name", hint, validate)
	if err != nil {
		if errors.Is(err, tui.ErrCancelled) {
			return "", ErrUserCancelled
		}
		return "", fmt.Errorf("device-name prompt: %w", err)
	}
	name = strings.TrimSpace(name)
	printNameAnswer(name)
	return name, nil
}

// printNameAnswer leaves the answered device-name question on screen.
func printNameAnswer(name string) {
	if name == "" {
		name = "auto-generated"
	}
	printAnswer(alsoOnPromptTerminal(os.Stdout), "Device name", name, false)
}

// wifiWillBeAsked and nameWillBeAsked say whether the person answers these at a
// prompt; when both are answered, no first-boot summary repeats them.
func wifiWillBeAsked(wifi wifiCLIOptions) bool { return !wifi.chosen() && isInteractiveTerminal() }
func nameWillBeAsked(flagName string) bool     { return flagName == "" && isInteractiveTerminal() }

// resolveProvisioningJSON runs EAB pre-enrollment per preOpts and returns the
// marshaled acme-enrollment.json, or nil when enrollment is skipped or not
// available. Full-OS images (disk/Orin/Thor) bake this; the ESP32 path uses
// resolveLiteInstallEnrollment and enrolls over USB after reboot. A blank
// *deviceName is filled in when the device is pre-enrolled, so the caller
// writes the name Cloud reserved.
func resolveProvisioningJSON(ctx context.Context, preOpts preEnrollOptions, deviceName *string) ([]byte, error) {
	name, plan, err := resolveFirstBootChoices(ctx, *deviceName, preOpts)
	if err != nil {
		return nil, err
	}
	*deviceName = name
	return mintProvisioningJSON(ctx, plan, deviceName)
}

// resolveFirstBootChoices asks whether to enroll in Wendy Cloud, then for the
// device name, which an enrolling install checks against the organization.
func resolveFirstBootChoices(ctx context.Context, deviceName string, preOpts preEnrollOptions) (string, *acmePreEnrollPlan, error) {
	plan, err := planProvisioning(ctx, preOpts)
	if err != nil {
		return "", nil, err
	}
	var auth *config.AuthConfig
	if plan != nil {
		auth = plan.auth
	}
	if len(preOpts.ownerKeys) > 0 {
		name, err := resolveDeviceName(deviceName, true)
		return name, nil, err
	}
	name, err := resolveInstallDeviceName(ctx, deviceName, auth, true)
	return name, plan, err
}

// settleRecoveryFirstBoot reserves the name in Cloud only after the flash is
// confirmed, so a declined flash leaves nothing reserved.
func settleRecoveryFirstBoot(ctx context.Context, c recoveryFlashConfirm, creds []wendyconf.WifiCredential, wifiAsked bool, requestedName string, preOpts *preEnrollOptions, force bool) (string, []byte, error) {
	summary := !(wifiAsked && nameWillBeAsked(requestedName) && preOpts.mode != preEnrollForced)
	if err := preOpts.chooseAccess(isInteractiveTerminal(), true); err != nil {
		return "", nil, err
	}
	name, plan, err := resolveFirstBootChoices(ctx, requestedName, *preOpts)
	if err != nil {
		return "", nil, err
	}
	cloud := cloudNotEnrolled
	if plan != nil {
		cloud = cloudWillPreEnroll
	}
	if len(preOpts.ownerKeys) > 0 {
		preOpts.closedDeviceName = name
	}
	if err := confirmRecoveryFlash(c, name, creds, cloud, summary, force); err != nil {
		return "", nil, err
	}
	fmt.Println() // the work starts a new stage
	provJSON, err := mintProvisioningJSON(ctx, plan, &name)
	return name, provJSON, err
}

// resolveInstallDeviceName refuses, when auth is set (the install enrolls), a
// name another device in the organization holds, before anything is erased.
func resolveInstallDeviceName(ctx context.Context, flagName string, auth *config.AuthConfig, required bool) (string, error) {
	if auth == nil {
		return resolveDeviceName(flagName, false)
	}
	taken := newNameChecker(ctx, auth)
	org := cachedCloudOrganizationName(auth)
	interactive := isInteractiveTerminal()
	suggestion := ""
	if flagName != "" {
		if err := validateDeviceName(flagName); err != nil {
			return "", fmt.Errorf("--device-name: %w", err)
		}
		if !taken(flagName) {
			return flagName, nil
		}
		if !interactive {
			return "", takenNameRefusal(flagName, org, noTTYHintInstall)
		}
		printTakenName(alsoOnPromptTerminal(os.Stdout), flagName, org)
		suggestion = suggestFreeName(flagName, maxDeviceNameLen, taken)
	} else if !interactive {
		if required {
			return "", fmt.Errorf("--pre-enroll requires --device-name: Wendy Cloud registers the device under that name")
		}
		return "", nil
	}

	rule := tui.ValidateFunc(validateDeviceName)
	hint := fmt.Sprintf("(required to pre-enroll; a-z, 0-9 and hyphens, starts with a letter, 3–%d chars)", maxDeviceNameLen)
	if !required {
		rule = optionalDeviceNameValidator
		hint = fmt.Sprintf("(a-z, 0-9 and hyphens, starts with a letter, 3–%d chars; empty = auto-generate)", maxDeviceNameLen)
	}
	validate := func(n string) error {
		if err := rule(n); err != nil {
			return err
		}
		if n = strings.TrimSpace(n); n != "" && taken(n) {
			return takenNameValidationError{msg: takenNameMessage(n, org) + " Try another name.", hint: takenNameHint(n)}
		}
		return nil
	}
	var name string
	var err error
	if suggestion != "" {
		name, err = promptDeviceNameDefault("Device name", hint, suggestion, validate)
	} else {
		name, err = promptDeviceName("Device name", hint, validate)
	}
	if err != nil {
		if errors.Is(err, tui.ErrCancelled) {
			return "", ErrUserCancelled
		}
		return "", fmt.Errorf("device-name prompt: %w", err)
	}
	name = strings.TrimSpace(name)
	printNameAnswer(name)
	return name, nil
}

// planProvisioning asks whether and with which session to pre-enroll; it
// reserves nothing in Cloud.
func planProvisioning(ctx context.Context, preOpts preEnrollOptions) (*acmePreEnrollPlan, error) {
	if preOpts.mode == preEnrollSkip {
		return nil, nil
	}
	cfg, err := config.Load()
	if err != nil {
		if preOpts.mode == preEnrollForced {
			return nil, fmt.Errorf("--pre-enroll: loading config: %w", err)
		}
		cfg = &config.Config{} // auto mode: treat an unreadable config as not logged in
	}
	return planACMEPreEnrollment(ctx, cfg, preOpts, isInteractiveTerminal())
}

// mintProvisioningJSON mints plan's credential as acme-enrollment.json; a nil
// plan, or a failure the person chose to continue past, bakes nothing. A name
// changed because Cloud found it taken is written back to *deviceName.
func mintProvisioningJSON(ctx context.Context, plan *acmePreEnrollPlan, deviceName *string) ([]byte, error) {
	if plan == nil {
		return nil, nil
	}
	prov, err := plan.mint(ctx, deviceName)
	if err != nil || prov == nil {
		return nil, err
	}
	return json.Marshal(prov)
}

// confirmOverwriteInternalDrive guards against accidentally wiping internal
// (non-removable) drives. The OS-level system disk is already filtered out by
// listAllDrives, but a non-system internal drive (e.g. a secondary SATA SSD
// on Windows) is still selectable via --drive — the existing y/n confirm is
// too easy to autopilot through. For those drives we either require an
// explicit --yes-overwrite-internal flag (non-interactive) or a typed device
// path (interactive).
func confirmOverwriteInternalDrive(d drive, force bool, yesOverwriteInternal bool) error {
	if d.IsRemovable || yesOverwriteInternal {
		return nil
	}
	if err := internalDriveRefusal(d, force, yesOverwriteInternal); err != nil {
		return err
	}
	w := tui.PromptWriter()
	fmt.Fprintf(w, "\n%s (%s) is an internal (non-removable) drive.\n", d.Name, d.DevicePath)
	fmt.Fprintln(w, "Typically WendyOS is installed to an SD card or USB drive — overwriting an internal drive will destroy whatever filesystem currently lives on it.")
	fmt.Fprintf(w, "To proceed, type the device path exactly:\n  %s\n> ", d.DevicePath)
	if readLineFn() != d.DevicePath {
		return fmt.Errorf("internal-drive overwrite cancelled (typed value did not match %s)", d.DevicePath)
	}
	return nil
}

// internalDriveRefusal is why confirmOverwriteInternalDrive would refuse d
// without asking anyone, or nil.
func internalDriveRefusal(d drive, force, yesOverwriteInternal bool) error {
	switch {
	case d.IsRemovable || yesOverwriteInternal:
		return nil
	case force:
		return fmt.Errorf("refusing to wipe non-removable drive %s (%s) with --force; pass --yes-overwrite-internal to confirm you really want to overwrite an internal drive", d.Name, d.DevicePath)
	case !isInteractiveTerminal():
		return usageErrorf("%s (%s) is an internal drive and there is no terminal to confirm it: pass --yes-overwrite-internal to overwrite it", d.Name, d.DevicePath)
	}
	return nil
}

// eraseDriveStep names erasing d in a needs-confirmation error.
func eraseDriveStep(d drive) string { return fmt.Sprintf("erasing %s (%s)", d.Name, d.DevicePath) }

// confirmEraseDrive asks before d is erased; --force skips the question.
func confirmEraseDrive(d drive, force bool) error {
	if !force && isInteractiveTerminal() {
		fmt.Fprintln(alsoOnPromptTerminal(os.Stdout))
	}
	ok, err := confirmInstallStep(eraseDriveStep(d),
		fmt.Sprintf("Writing will ERASE ALL DATA on %s (%s). Continue?", d.Name, d.DevicePath), false, force)
	if err != nil {
		return err
	}
	if !ok {
		fmt.Println("Cancelled.")
		return ErrUserCancelled
	}
	if !force {
		printAnswer(alsoOnPromptTerminal(os.Stdout), fmt.Sprintf("Erase %s (%s)?", d.DevicePath, eraseDriveLabel(d)), "yes", true)
	}
	return nil
}

// eraseDriveLabel names the drive and its size for the answered erase question.
func eraseDriveLabel(d drive) string {
	if d.SizeBytes > 0 {
		return d.Name + ", " + formatBytes(d.SizeBytes)
	}
	return d.Name
}

// resolveFirstBootWiFi resolves first-boot Wi-Fi and, when it was asked,
// leaves the answer on screen.
func resolveFirstBootWiFi(wifi wifiCLIOptions) ([]wendyconf.WifiCredential, error) {
	asked := wifiWillBeAsked(wifi)
	creds, err := resolveWiFiCredentialsList(wifi)
	if err == nil && asked {
		answer := "none"
		if len(creds) > 0 {
			answer = strings.Join(wifiSummaryNames(creds), ", ")
		}
		printAnswer(alsoOnPromptTerminal(os.Stdout), "Wi-Fi", answer, false)
	}
	return creds, err
}

// diskInstallSettled is what installLinuxImage writes, settled before the download.
type diskInstallSettled struct {
	storage          string
	imgInfo          *imageInfo
	creds            []wendyconf.WifiCredential
	name             string
	provisioningJSON []byte
}

// settleDiskInstall picks d's image and refuses a drive too small for it
// before any first-boot question, then settles first boot and confirms the
// erase; only after that is anything reserved in Cloud.
func settleDiskInstall(ctx context.Context, deviceKey string, device pickerDevice, version string, d drive, rootfsOnly, noBmap bool, storageOverride string, wifi wifiCLIOptions, deviceName string, preOpts preEnrollOptions, force, yesOverwriteInternal bool) (diskInstallSettled, error) {
	// Resolve image metadata for the target storage. A USB-attached drive is
	// ambiguous (SD card in a reader vs NVMe SSD in an enclosure), so the
	// variant is chosen from what this manifest version publishes — see
	// manifestStorage. Pass --storage to override.
	ver, ok := device.Manifest.Versions[version]
	if !ok {
		return diskInstallSettled{}, fmt.Errorf("version %s not found in device manifest", version)
	}
	storage := manifestStorage(ver, d.StorageType, d.MediaFixed, storageOverride)

	// A USB-attached SD reader and an SSD enclosure are indistinguishable by bus
	// type, and not every platform reports fixed-media signals. When the variant
	// is a guess on a dual-variant device, ask the user which slot the drive is
	// for rather than silently picking the wrong image (a wrong guess can produce
	// a non-booting device). Non-interactive runs keep the manifest default.
	if storageOverride == "" && storageChoiceAmbiguous(ver, d.StorageType, d.MediaFixed) && isInteractiveTerminal() {
		bootNVMe, err := tui.ConfirmNoDefault(fmt.Sprintf(
			"Can't tell if %s is an SD card or an SSD. Will it boot from the NVMe/SSD slot?",
			d.DevicePath))
		if err != nil {
			return diskInstallSettled{}, err
		}
		if bootNVMe {
			storage = "nvme"
		} else {
			storage = "sd"
		}
	} else if storageOverride == "" && d.MediaFixed && storage == "nvme" {
		// Auto-detected an SSD enclosure. Surface the inference and the override
		// so a surprising choice is at least visible and reversible.
		installNote(os.Stdout, "Detected a fixed SSD on %s — using the NVMe image (pass --storage sd to override).", d.DevicePath)
	}

	fmt.Println()
	installHeader(os.Stdout, device.Name, version, d.DevicePath, installImageDetail(d, storage))
	fmt.Println()
	var imgInfo *imageInfo
	var err error
	if rootfsOnly && ver.InstallMode == "recovery" {
		imgInfo, err = getRootfsOnlyImageInfo(device.Manifest, version, storage)
	} else {
		imgInfo, err = getImageInfo(device.Manifest, version, storage)
	}
	if err != nil {
		return diskInstallSettled{}, fmt.Errorf("getting image info: %w", err)
	}

	// Refuse a too-small drive before the prompts, pre-enrollment and download.
	if err := preflightImageFits(deviceKey, version, storage, imgInfo, d, noBmap); err != nil {
		return diskInstallSettled{}, err
	}

	creds, name, plan, err := confirmDiskInstall(ctx, d, wifi, deviceName, preOpts, force, yesOverwriteInternal)
	if err != nil {
		return diskInstallSettled{}, err
	}
	fmt.Println() // the work starts a new stage
	// Reserving the name in Cloud waits for the erase confirm, so a declined
	// install leaves nothing reserved and its retry can use the same name.
	provisioningJSON, err := mintProvisioningJSON(ctx, plan, &name)
	if err != nil {
		return diskInstallSettled{}, err
	}
	return diskInstallSettled{storage: storage, imgInfo: imgInfo, creds: creds, name: name, provisioningJSON: provisioningJSON}, nil
}

// confirmDiskInstall settles what first boot will apply, including whether to
// pre-enroll, and shows it before asking to erase d, so nothing that changes
// the result is asked afterwards. The returned plan is minted only after this.
func confirmDiskInstall(ctx context.Context, d drive, wifi wifiCLIOptions, deviceName string, preOpts preEnrollOptions, force, yesOverwriteInternal bool) ([]wendyconf.WifiCredential, string, *acmePreEnrollPlan, error) {
	answered := wifiWillBeAsked(wifi) && nameWillBeAsked(deviceName) && preOpts.mode != preEnrollForced
	creds, err := resolveFirstBootWiFi(wifi)
	if err != nil {
		return nil, "", nil, err
	}
	// Answers to the enrollment and name questions are wasted if the erase cannot be confirmed.
	if err := internalDriveRefusal(d, force, yesOverwriteInternal); err != nil {
		return nil, "", nil, err
	}
	if err := checkInstallConfirmable(eraseDriveStep(d), force); err != nil {
		return nil, "", nil, err
	}
	name, plan, err := resolveFirstBootChoices(ctx, deviceName, preOpts)
	if err != nil {
		return nil, "", nil, err
	}
	cloud := cloudNotEnrolled
	if plan != nil {
		cloud = cloudWillPreEnroll
	}
	if !answered {
		printProvisioningSummary(alsoOnPromptTerminal(os.Stdout), name, creds, cloud)
	}
	if err := confirmOverwriteInternalDrive(d, force, yesOverwriteInternal); err != nil {
		return nil, "", nil, err
	}
	if err := confirmEraseDrive(d, force); err != nil {
		return nil, "", nil, err
	}
	return creds, name, plan, nil
}

// checkImageFitsDrive refuses a write the drive cannot hold, for an image
// without a GPT that fitImageToDrive can rewrite: such an image's partitions
// are only known to end within it, so a truncated copy may never boot.
// An unknown size on either side skips the check.
func checkImageFitsDrive(imageSize int64, d drive) error {
	if imageSize <= 0 || d.SizeBytes <= 0 || imageSize <= d.SizeBytes {
		return nil
	}
	return driveTooSmallError(d, formatBytes(imageSize))
}

func driveTooSmallError(d drive, need string) error {
	return fmt.Errorf("%s (%s) is too small for this image: it holds %s but the image needs %s; use a larger SD card or drive",
		d.Name, d.DevicePath, formatBytes(d.SizeBytes), need)
}

// preflightImageFits checks the drive against the published bmap, which is
// known before the image is downloaded. Any fetch or parse failure is ignored;
// the check before the write, against the image's partition table, still
// applies.
func preflightImageFits(deviceKey, version, storage string, img *imageInfo, d drive, noBmap bool) error {
	if noBmap || img.BmapURL == "" || d.SizeBytes <= 0 {
		return nil
	}
	path, err := osCachedBmapPath(deviceKey, version, storage)
	if err != nil || downloadBmap(img.BmapURL, path) != nil {
		return nil
	}
	parsed, err := parseBmap(readFileOrNil(path))
	if err != nil {
		return nil
	}
	if dataEnd, ok := bmapDataEndBeforeBackupGPT(parsed); ok {
		if dataEnd > d.SizeBytes {
			return driveTooSmallError(d, "at least "+formatBytes(dataEnd))
		}
		return nil
	}
	return checkImageFitsDrive(parsed.ImageSize, d)
}

// gptBackupMaxBytes bounds a backup GPT: 32 sectors of entries plus the
// header, at 4096-byte sectors.
const gptBackupMaxBytes = 33 * 4096

// bmapDataEndBeforeBackupGPT reports where an image's mapped data ends when
// its last mapped range looks like a backup GPT: a short range that ends the
// image. The drive need not reach that range (fitImageToDrive rewrites it at
// the drive's end), so this is a lower bound for what the drive must hold;
// the partition table, read once the image is local, gives the exact size.
func bmapDataEndBeforeBackupGPT(b *Bmap) (int64, bool) {
	n := len(b.Ranges)
	if n < 2 {
		return 0, false
	}
	last := b.Ranges[n-1]
	start := last.First * b.BlockSize
	if (last.Last+1)*b.BlockSize < b.ImageSize || b.ImageSize-start > gptBackupMaxBytes {
		return 0, false
	}
	return min((b.Ranges[n-2].Last+1)*b.BlockSize, b.ImageSize), true
}

// provisionConfigPartitionFn is the provisioning entry point used by
// provisionConfigWithRetry. It is a package var so tests can stub the real
// network + disk work it performs.
var provisionConfigPartitionFn = provisionConfigPartition

// confirmProvisioningRetry asks whether to re-attempt config-partition
// provisioning after a failure. Declared as a var so tests can drive the loop.
var confirmProvisioningRetry = func() (bool, error) {
	return tui.Confirm("Retry writing provisioning data to the config partition?")
}

// provisionConfigWithRetry writes provisioning data — the agent binary, WiFi
// credentials, device name, and pre-enrollment material — to the config
// partition of a freshly imaged drive.
//
// A provisioning failure is never fatal. By the time we get here the OS image
// is already written to the drive, so the device boots regardless: it runs the
// agent baked into the image and fetches updates and configuration after first
// boot. Treating "couldn't download the agent update" or "couldn't locate the
// config partition" as a failure to flash the OS is misleading — so we surface
// it as a warning instead, loudly when the user explicitly asked for --wifi /
// --device-name / --pre-enroll (that input did not reach the device), and on an
// interactive terminal we offer to retry — e.g. after re-seating an SD card
// whose config partition could not be located.
// It returns the final provisioning error when the user explicitly asked for
// provisioning and it was not applied, so the caller can exit non-zero instead
// of printing "Successfully installed" over dropped input (WendyOS#1562: the
// config-partition write failed, --wifi and --device-name never reached the
// card, and the install still reported success — which read as the device
// ignoring its configuration rather than never receiving it). When provisioning
// was not requested it stays advisory and returns nil. A config partition left
// mounted is always returned, and never retried: alone, it means the files landed.
//
// If the drive drops off the bus mid-write (WDY-3974: a USB NVMe enclosure
// reset and every retry hit the same vanished /dev/disk8), retrying its old
// device path cannot work, and after a replug that path may name another disk.
// So the user is told to unplug and replug it, and a retry first waits for the
// drive to reappear and re-resolves it by the identity recorded before the
// first attempt — refusing to write when that identity is unknown or matches
// more than one drive. It returns the drive where it is now attached, and
// attached=false when it disconnected and was not found again: its old path
// must not be touched (marked, ejected) then.
func provisionConfigWithRetry(ctx context.Context, d drive, creds []wendyconf.WifiCredential, deviceName string, provisioningJSON []byte, requested bool, seed agentSeed) (_ drive, attached bool, _ error) {
	// Fingerprint the drive while it is certainly the one just imaged. Only an
	// interactive run retries, so only it needs this.
	var id driveIdentity
	var idErr error
	if isInteractiveTerminal() {
		// Right after the image write the OS can still describe the drive's
		// previous partition table; fingerprint the one just written.
		rescanPartitionTableFn(d)
		id, idErr = readDriveIdentityFn(d)
	}
	// relocate is set once d has disconnected and cleared once it is found
	// again by identity: while set, d's device path is not known to be ours.
	relocate := false

	installNote(os.Stdout, "Writing first-boot settings...")
	agentVersion, err := provisionConfigPartitionFn(d, creds, deviceName, provisioningJSON, seed)
	// skip ends the loop when the user declines a retry.
	skip := func() (drive, bool, error) {
		if requested {
			fmt.Println("Skipping provisioning. Re-run 'wendy os install' to apply it, or configure the device after it boots.")
			return d, !relocate, err
		}
		return d, !relocate, nil
	}
	for err != nil {
		notApplied, stillMounted := splitStillMounted(err)
		if notApplied == nil {
			// Only the unmount failed; the caller reports the mount.
			installDone(os.Stdout, "First-boot settings written", firstBootWrittenDetail(agentVersion))
			return d, !relocate, stillMounted
		}
		if requested {
			fmt.Println()
			installWarn(os.Stdout, "Could not apply provisioning data — --binary / --wifi / --device-name / --pre-enroll were requested but not written: %v", err)
		} else {
			fmt.Println()
			installWarn(os.Stdout, "Could not pre-configure the agent on the config partition: %v", err)
		}
		fmt.Println("The OS image itself was written successfully — the device will still boot, run the agent baked into the image, and fetch updates after first boot.")

		relocate = relocate || driveDisconnected(d, err)

		// A retry would mount the still-mounted partition a second time.
		var mounted *configStillMountedError
		leftMounted := errors.As(err, &mounted)
		if !isInteractiveTerminal() || leftMounted {
			if requested {
				fmt.Println("Re-run 'wendy os install' to apply the requested provisioning, or configure the device after it boots.")
				return d, !relocate, err
			}
			if leftMounted {
				return d, !relocate, mounted
			}
			return d, !relocate, nil
		}

		if relocate {
			if !id.usable() {
				reason := "no size or GPT GUID was readable"
				if idErr != nil {
					reason = idErr.Error()
				}
				fmt.Printf("\nThe drive %s disconnected, and wendy could not record its identity before it did (%s), so it cannot confirm that a reconnected drive is the one it just imaged. Not retrying, so provisioning data cannot land on the wrong drive.\n", d.DevicePath, reason)
				if requested {
					fmt.Println("Re-run 'wendy os install' to apply the requested provisioning, or configure the device after it boots.")
					return d, false, err
				}
				return d, false, nil
			}
			switch {
			case errors.Is(err, errDriveAmbiguous):
				// The error already names the matching drives and what to do.
			case errors.Is(err, errDriveNotReconnected):
				fmt.Println("\n" + replugGuidance)
			default:
				fmt.Printf("\nThe drive %s disconnected — it no longer shows up as a disk, so retrying right away would fail the same way.\n", d.DevicePath)
				fmt.Println(replugGuidance)
			}
		}

		retry, confirmErr := confirmProvisioningRetry()
		if confirmErr != nil || !retry {
			return skip()
		}

		if relocate {
			found, findErr := awaitReconnectedDrive(ctx, id)
			if ctx.Err() != nil {
				// Ctrl-C while waiting counts as declining the retry.
				return skip()
			}
			if findErr != nil {
				// Back to the prompt without touching any disk.
				err = findErr
				continue
			}
			d, relocate = found, false
		}
		agentVersion, err = provisionConfigPartitionFn(d, creds, deviceName, provisioningJSON, seed)
	}
	installDone(os.Stdout, "First-boot settings written", firstBootWrittenDetail(agentVersion))
	return d, true, nil
}

// provisionConfigPartition seeds the local agent or downloads the latest one
// for the image's channel, and returns the seeded agent's version.
func provisionConfigPartition(d drive, creds []wendyconf.WifiCredential, deviceName string, provisioningJSON []byte, seed agentSeed) (string, error) {
	if agent := seed.local; agent != nil {
		return "local", writeConfigPartition(d, configAgent{data: agent.data, local: true, ownerKeys: seed.ownerKeys}, creds, deviceName, provisioningJSON)
	}
	agentBinary, agentVer, err := seedAgent(seed)
	if err != nil {
		return "", fmt.Errorf("resolving agent binary: %w", err)
	}
	return agentVer, writeConfigPartition(d, configAgent{data: agentBinary, ownerKeys: seed.ownerKeys}, creds, deviceName, provisioningJSON)
}

// maxFlashAttempts bounds installESP32Firmware's retry loop so a permanently
// unresolvable failure (an unkillable port holder, a device that never comes
// back) stops instead of looping on default-Yes prompts forever.
const maxFlashAttempts = 5

// flashRetryAction decides what happens after a flash attempt finished with
// flashErr. Pure — no prompting, no I/O — so the rules stay testable without
// hardware. Exactly one of the results is meaningful:
//
//	retry=false, fatal=nil   the flash succeeded; stop
//	retry=false, fatal!=nil  give up and return fatal
//	retry=true,  fatal=nil   the caller may run its interactive retry flow
func flashRetryAction(flashErr error, interactive bool) (retry bool, fatal error) {
	if flashErr == nil {
		return false, nil
	}

	// User cancellation is not a flash failure. tui.ProgressModel reports q,
	// Ctrl+C and SIGINT as context.Canceled, and the retry prompt defaults to
	// Yes — without this, one Enter after Ctrl+C restarts the very flash the
	// user just stopped. Same guard the disk-flash path above uses.
	if errors.Is(flashErr, context.Canceled) {
		return false, flashErr
	}

	if !interactive {
		return false, fmt.Errorf("flashing failed: %w", flashErr)
	}
	return true, nil
}

// resolveESP32InstallSerialPortsFn is the install-port scan; tests replace it.
var resolveESP32InstallSerialPortsFn = discovery.ResolveESP32InstallSerialPorts

// installESP32Firmware handles the ESP32 path: detect device → download → flash.
// board is a Wendy Lite catalog board name, e.g. "esp32c6_generic_native". An empty
// selection scans install-capable serial ports. A device passed by the run
// command was selected through native USB before the reinstall prompt.
func installESP32Firmware(ctx context.Context, nightly bool, version, board string, selectedBoard serialsession.Board, wifi wifiCLIOptions, deviceName string, preOpts preEnrollOptions) error {
	target, err := WendyLiteTargetForBoard(board)
	if err != nil {
		return err
	}
	expectedChip, err := chipModelForTarget(target)
	if err != nil {
		return err
	}

	// Find the board before asking for Wi-Fi, name or enrollment: a missing
	// board must be reported before any question.
	interactive := !jsonOutput && isInteractiveTerminal()
	serialDevice, selectedBoard, err := detectLiteInstallPort(selectedBoard, interactive)
	if err != nil {
		return err
	}

	if preOpts.mode == preEnrollForced {
		if err := checkLiteImageCanEnroll(board); err != nil {
			return err
		}
	}

	prov, err := resolveLiteProvisioning(ctx, wifi, deviceName, preOpts)
	if err != nil {
		return err
	}
	if prov.auth != nil {
		if err := checkLiteImageCanEnroll(board); err != nil {
			return err
		}
	}
	if err := checkLiteInstallPort(serialDevice, prov); err != nil {
		return err
	}

	installNote(os.Stdout, "Fetching Wendy Lite firmware...")
	firmwareID, err := WendyLiteFirmwareID(board)
	if err != nil {
		return err
	}
	asset, err := fetchFirmwareFromManifest(ctx, firmwareID, version, nightly)
	if err != nil {
		return fmt.Errorf("fetching firmware: %w", err)
	}
	installNote(os.Stdout, "Found firmware: %s v%s", asset.Name, asset.Version)
	if asset.Companion != nil && asset.Size > maxFlashSize {
		return fmt.Errorf("host firmware is too large (%d bytes, maximum %d)", asset.Size, maxFlashSize)
	}
	if asset.Companion != nil && expectedChip != chipESP32P4 {
		return fmt.Errorf("firmware %s v%s has companion metadata for a board without an ESP32-P4 host", asset.Name, asset.Version)
	}
	if asset.Companion != nil && serialDevice.Transport != discovery.SerialTransportNativeUSB {
		return fmt.Errorf("this firmware includes an ESP-Hosted companion update. Connect the P4's native USB port to install both images")
	}

	// Reuse a cached download from a previous run when one exists; otherwise
	// download with a progress bar. The cached file persists across runs and
	// is only removed via `wendy cache clear`/`cache list`.
	fwPath, err := resolveFirmware(ctx, asset)
	if err != nil {
		return fmt.Errorf("resolving firmware: %w", err)
	}

	// Include configuration into the flash image.

	img, err := LoadEspFlashImage(fwPath)
	if err != nil {
		return fmt.Errorf("loading firmware image: %w", err)
	}

	if asset.Checksum != "" && (int64(len(img.Bytes())) != asset.Size ||
		fmt.Sprintf("%x", sha256.Sum256(img.Bytes())) != asset.Checksum) {
		return fmt.Errorf("host firmware changed before flashing")
	}

	payload, err := wendyConfPayload(prov.conf)
	if err != nil {
		return fmt.Errorf("serializing device config: %w", err)
	}
	if err := img.SetPartition("wendy_conf", payload); err != nil {
		return fmt.Errorf("writing config to firmware image: %w", err)
	}

	var companion *liteCompanionDownload
	if asset.Companion != nil {
		companion = &liteCompanionDownload{companion: asset.Companion, url: gcsBaseURL + "/" + asset.Companion.Path}
	}
	return flashLiteImage(ctx, img, expectedChip, serialDevice, selectedBoard, prov, asset.Version, companion)
}

// liteProvisioning is the device configuration of a Wendy Lite install: the
// content of the wendy_conf partition, and the Cloud account to enroll with
// after flashing.
type liteProvisioning struct {
	conf  *litepb.WendyConf
	creds []wendyconf.WifiCredential
	name  string             // the device name; empty: the device makes one
	auth  *config.AuthConfig // nil: no enrollment
}

// resolveLiteProvisioning gets the Wi-Fi networks, the Cloud enrollment and
// the device name of a Wendy Lite install from the flags, else asks for
// them. Enrollment itself runs after flashing (see flashLiteImage).
func resolveLiteProvisioning(ctx context.Context, wifi wifiCLIOptions, deviceName string, preOpts preEnrollOptions) (*liteProvisioning, error) {
	wifi.MaxNetworks = liteMaxWiFiNetworks
	fmt.Println() // the first-boot questions start a new stage
	creds, err := resolveFirstBootWiFi(wifi)
	if err != nil {
		return nil, err
	}

	var auth *config.AuthConfig
	if preOpts.mode != preEnrollSkip {
		cfg, cfgErr := config.Load()
		if cfgErr != nil {
			if preOpts.mode == preEnrollForced {
				return nil, fmt.Errorf("--pre-enroll: loading config: %w", cfgErr)
			}
			cfg = &config.Config{} // auto mode: treat an unreadable config as not logged in
		}
		auth, err = resolveLiteInstallEnrollment(ctx, cfg, preOpts, isInteractiveTerminal())
		if err != nil {
			return nil, err
		}
	}

	// A blank name stays allowed: the board then enrolls under its own name,
	// which only it can report after the flash.
	name, err := resolveInstallDeviceName(ctx, deviceName, auth, false)
	if err != nil {
		return nil, err
	}
	if !(wifiWillBeAsked(wifi) && nameWillBeAsked(deviceName) && preOpts.mode != preEnrollForced) {
		printProvisioningSummary(alsoOnPromptTerminal(os.Stdout), name, creds, "")
	}

	conf, err := buildWendyConf(creds, name, nil)
	if err != nil {
		return nil, fmt.Errorf("building Wendy config: %w", err)
	}
	if conf.Wifi != nil && len(conf.Wifi.Networks) > liteMaxWiFiNetworks {
		return nil, tooManyWiFiNetworks(liteMaxWiFiNetworks)
	}
	return &liteProvisioning{conf: conf, creds: creds, name: name, auth: auth}, nil
}

// detectLiteInstallPort returns the serial port to flash Wendy Lite to and
// the physical board behind it. A board selected by the caller is flashed
// through native USB. Without one, the install-capable ESP32 ports are
// scanned, and the user picks one when there are several.
func detectLiteInstallPort(selected serialsession.Board, interactive bool) (discovery.SerialPortInfo, serialsession.Board, error) {
	if selected.Port != "" {
		return discovery.SerialPortInfo{Port: selected.Port, Transport: discovery.SerialTransportNativeUSB}, selected, nil
	}
	installNote(os.Stdout, "Scanning for ESP32 devices...")

	// A device that's rebooting on its own can drop off and reappear on
	// the USB bus as it re-enumerates, so a single scan can miss it.
	// Retry briefly rather than failing on the very first attempt.
	deadline := time.Now().Add(1 * time.Second)
	var devices []discovery.SerialPortInfo
	var err error
	for {
		devices, err = resolveESP32InstallSerialPortsFn()
		if err == nil && len(devices) == 0 {
			err = fmt.Errorf("no ESP32 serial port found")
		}
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		fmt.Println("\nNo ESP32 device detected.")
		fmt.Println("Make sure your ESP32 is connected via USB and in bootloader mode.")
		fmt.Println("To enter bootloader mode: hold the BOOT button, press RESET, then release BOOT.")
		return discovery.SerialPortInfo{}, serialsession.Board{}, fmt.Errorf("ESP32 not found: %w", err)
	}
	// Bind each picker row before the operator chooses. Ports can be
	// recycled while the picker, provisioning prompts or download is open.
	boards := make(map[string]serialsession.Board, len(devices))
	for _, device := range devices {
		boards[device.Port] = serialsession.Resolve(device.Port)
	}
	port, err := selectESP32InstallDevice(devices, discovery.SerialPortInfo{}, interactive, pickFromItems)
	if err != nil {
		return discovery.SerialPortInfo{}, serialsession.Board{}, err
	}
	return port, boards[port.Port], nil
}

// checkLiteInstallPort refuses a port that cannot enroll the device after
// flashing when prov has an account, then reports the port to flash.
func checkLiteInstallPort(port discovery.SerialPortInfo, prov *liteProvisioning) error {
	if prov.auth != nil && port.Transport != discovery.SerialTransportNativeUSB {
		return fmt.Errorf("ESP32 enrollment requires native USB after flashing; connect the board's native USB port, or install with --pre-enroll=false and run 'wendy device enroll' over native USB later")
	}
	fmt.Println() // the work starts a new stage
	fmt.Println(esp32InstallCandidateMessage(port))
	return nil
}

// flashLiteImage flashes a Wendy Lite flash image to selectedBoard, found at
// serialDevice, with the retry prompts, installs the ESP-Hosted companion when
// there is one, then enrolls the device when prov has an account. The board
// stays reserved for this command until it returns. version names the
// firmware in the messages and in the enrollment; it can be empty. companion
// is the ESP-Hosted companion image, downloaded or built; nil for firmware
// without one.
func flashLiteImage(ctx context.Context, img *EspFlashImage, expectedChip chipModel, serialDevice discovery.SerialPortInfo, selectedBoard serialsession.Board, prov *liteProvisioning, version string, companion *liteCompanionDownload) error {
	interactive := !jsonOutput && isInteractiveTerminal()
	enrollmentAuth := prov.auth
	provCreds := prov.creds

	var err error
	var flashLease *serialsession.Lease
	defer func() {
		if flashLease != nil {
			flashLease.Close()
		}
	}()

	// Flash with progress bar. Retries on failure: a busy port gets an extra
	// offer to identify and kill whatever holds it; any other failure just
	// gets the plain retry prompt. Prompting is skipped entirely when the run
	// isn't interactive or is producing JSON, so those fail immediately on the
	// first attempt, unchanged from before this loop existed.
	for attempt := 1; ; attempt++ {
		if enrollmentAuth != nil && serialDevice.Transport != discovery.SerialTransportNativeUSB {
			return fmt.Errorf("ESP32 enrollment requires native USB; select the board's native USB port, or install with --pre-enroll=false")
		}
		if companion != nil && serialDevice.Transport != discovery.SerialTransportNativeUSB {
			return fmt.Errorf("this firmware includes an ESP-Hosted companion update. Select the P4's native USB port")
		}
		if serialDevice.Transport == discovery.SerialTransportUARTBridge {
			fmt.Fprintln(alsoOnPromptTerminal(os.Stderr), tui.WarningMessage(esp32UARTBridgeInstallWarning(len(provCreds) > 0)))
			if requiresESP32UARTConfirmation(serialDevice, len(provCreds) > 0, interactive) &&
				!confirmDefaultNoFn("Continue flashing through USB-UART without WiFi?") {
				return ErrUserCancelled
			}
		}

		if flashLease == nil {
			notice := time.AfterFunc(2*time.Second, func() {
				fmt.Fprintf(alsoOnPromptTerminal(os.Stderr), "Waiting for another Wendy command to release %s...\n", selectedBoard.Port)
			})
			ctx, flashLease, err = serialsession.ReserveFlash(ctx, selectedBoard)
			notice.Stop()
			if errors.Is(err, serialsession.ErrBusy) {
				return fmt.Errorf("reserving USB board for installation: %w; stop the other command using it, such as `wendy device logs`, and try again", err)
			}
			if err != nil {
				return fmt.Errorf("reserving USB board for installation: %w", err)
			}
		}
		serialDevice.Port, err = flashLease.Board.CurrentPort()
		if err != nil {
			return fmt.Errorf("locating selected board for installation: %w", err)
		}

		fmt.Println()
		var flashErr error
		if interactive {
			flashProg := tui.NewProgress(fmt.Sprintf("Flashing to %s...", serialDevice.Port))
			fp := tui.NewProgressProgram(flashProg)

			flashCtx, stopFlash := context.WithCancel(ctx)
			flashDone := make(chan struct{})
			go func() {
				defer close(flashDone)
				flashErr := flashFirmwareBytesContext(flashCtx, serialDevice.Port, img.Bytes(), serialDevice.Transport, expectedChip, func(pct float64) {
					fp.Send(tui.ProgressUpdateMsg{Percent: pct})
				})
				fp.Send(tui.ProgressDoneMsg{Err: flashErr})
			}()

			flashFinal, err := tui.RunProgram(fp)
			stopFlash()
			<-flashDone // keep the physical reservation until the ROM writer has released its port
			if err != nil {
				return fmt.Errorf("flash TUI: %w", err)
			}
			flashErr = flashFinal.(tui.ProgressModel).Err()
		} else {
			// No terminal for the progress bar: it would open /dev/tty.
			// Same stream as the progress bar.
			fmt.Fprintf(os.Stderr, "Flashing to %s...\n", serialDevice.Port)
			flashErr = flashFirmwareBytesContext(ctx, serialDevice.Port, img.Bytes(), serialDevice.Transport, expectedChip, plainFlashProgress(os.Stderr))
		}

		retry, fatal := flashRetryAction(flashErr, interactive)
		if fatal != nil {
			return fatal
		}
		if !retry {
			break
		}

		// Cap the attempts: a holder that can't be killed (root-owned, say)
		// would otherwise fail busy identically forever, and every prompt in
		// this loop defaults to Yes.
		if attempt >= maxFlashAttempts {
			return fmt.Errorf("flashing failed after %d attempts: %w", attempt, flashErr)
		}

		retriedAutomatically := false
		if errors.Is(flashErr, errPortBusy) {
			retriedAutomatically = offerPortBusyRetry(serialDevice.Port)
		}
		if !retriedAutomatically && !confirmFn("Do you want to try again?") {
			return fmt.Errorf("flashing failed: %w", flashErr)
		}
	}

	if err := flashLease.NotifyBoardChanged(); err != nil {
		return fmt.Errorf("firmware flashed but could not notify the USB monitor: %w", err)
	}
	if companion != nil {
		serialDevice, err = installLiteCompanion(ctx, serialDevice, interactive, companion)
		if err != nil {
			return fmt.Errorf("P4 firmware was flashed, but the ESP-Hosted companion install could not be verified: %w", err)
		}
	}
	var enroll func() error
	if enrollmentAuth != nil {
		enroll = func() error {
			return enrollInstalledLite(ctx, serialDevice, enrollmentAuth, prov.name, version, interactive)
		}
	}
	return finishLiteInstall(os.Stdout, version, enroll)
}

// plainFlashProgress returns a flash progress callback (pct from 0 to 1)
// that prints a line at each 10%, for a run without a terminal.
func plainFlashProgress(w io.Writer) func(pct float64) {
	next := 10
	return func(pct float64) {
		done := int(pct * 100)
		if done < next {
			return
		}
		fmt.Fprintf(w, "  %d%%\n", done/10*10)
		next = done/10*10 + 10
	}
}

func esp32InstallCandidateMessage(device discovery.SerialPortInfo) string {
	if device.Transport == discovery.SerialTransportUARTBridge {
		return fmt.Sprintf("Found USB-UART candidate at %s (the ESP32 model will be verified before writing)", device.Port)
	}
	return fmt.Sprintf("Found native ESP32 USB candidate at %s (the ESP32 model will be verified before writing)", device.Port)
}

func esp32UARTBridgeInstallWarning(hasWiFi bool) string {
	const base = "This USB-UART connection can flash Wendy Lite, but it cannot carry Wendy's runtime USB connection after installation."
	if hasWiFi {
		return base + " Wendy will rely on the configured WiFi network, or you can reconnect using the board's native USB port."
	}
	return base + " No WiFi network is configured, so reconnect using the board's native USB port or reinstall with WiFi to manage the device."
}

func requiresESP32UARTConfirmation(device discovery.SerialPortInfo, hasWiFi, interactive bool) bool {
	return device.Transport == discovery.SerialTransportUARTBridge && !hasWiFi && interactive
}
