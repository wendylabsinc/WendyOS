//go:build darwin || linux || windows

package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/spf13/cobra"
	liteinstall "github.com/wendylabsinc/wendy/go/installer/lite"
	"github.com/wendylabsinc/wendy/go/internal/cli/liteprompt"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/buildlog"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/espidftoolchain"
	"github.com/wendylabsinc/wendy/go/internal/shared/litefirmware"
	"github.com/wendylabsinc/wendy/go/internal/shared/processoutput"
	"github.com/wendylabsinc/wendy/go/internal/shared/serialsession"
	"github.com/wendylabsinc/wendy/go/litebuild"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// liteBuildValue is the install picker value of the entry that builds Wendy
// Lite from source with the configurator, then flashes it. The wlite_ prefix
// puts it in the Microcontrollers tab.
const liteBuildValue = "wlite_build"

// liteBuildDeviceType is the --device-type of the same entry.
const liteBuildDeviceType = "esp32"

// liteBuildS31Value is the install picker value of a detected ESP32-S31 in
// ROM download mode: the Wendy Lite build with the S31 chip given.
const liteBuildS31Value = "wlite_build_esp32s31"

// liteCatalogInstallEnv brings back the installs of the published Wendy
// Lite firmware: the ESP32 targets of the install picker (then a board
// model), a detected ESP32-S31 leading to them, and the reinstall offer of
// wendy run. Without it, all of them build Wendy Lite (runLiteBuild).
// Deliberately undocumented.
const liteCatalogInstallEnv = "WENDY_LITE_CATALOG_INSTALL"

// liteCatalogInstallEnabled reports whether liteCatalogInstallEnv is true.
func liteCatalogInstallEnabled() bool {
	enabled, err := strconv.ParseBool(os.Getenv(liteCatalogInstallEnv))
	return err == nil && enabled
}

// litePickerItems returns the Microcontrollers entries of the install
// picker: the published-firmware targets when liteCatalogInstallEnabled,
// with their boards for the picker's device map, then the Wendy Lite build.
func litePickerItems(ctx context.Context, nightly bool) (items []tui.PickerItem, boards []WendyLiteBoard) {
	if liteCatalogInstallEnabled() {
		var targets []WendyLiteTarget
		boards, targets = fetchLiteCatalog(ctx, nightly)
		for _, t := range targets {
			items = append(items, tui.PickerItem{
				Name:    t.DisplayName,
				Section: "Wendy Lite",
				SortKey: "1_lite_" + strings.ToLower(t.DisplayName),
				Value:   "wlite_target_" + t.Name,
			})
		}
	}
	return append(items, liteBuildPickerItem()), boards
}

// liteBuildOptionsFor returns the build options of the install picker
// selection, and false when the selection is not a Wendy Lite build. A
// detected ESP32-S31 gives its chip.
func liteBuildOptionsFor(selected string, o liteBuildOptions) (liteBuildOptions, bool) {
	switch selected {
	case liteBuildValue:
		return o, true
	case liteBuildS31Value:
		o.required = map[string]string{litebuild.Chip: "esp32s31"}
		return o, true
	}
	return o, false
}

// liteBuildOptions are the inputs of runLiteBuild.
type liteBuildOptions struct {
	nightly bool
	version string // --version: a Wendy Lite version, branch or commit
	// attrs are the --build-attr flags: a bad name or value is an error.
	attrs map[string]string
	// required are values that the caller knows: the chip of a detected
	// board, the app type that wendy run needs. A --build-attr of the same
	// name wins. A value that the master configuration does not accept is
	// skipped: the chip check before flashing still protects the board.
	required   map[string]string
	wifi       wifiCLIOptions
	deviceName string
	preOpts    preEnrollOptions
	// board is the board to flash; empty, the ESP32 ports are scanned.
	board serialsession.Board
	// versionHint replaces "Specify a Wendy Lite version with --version" in
	// the error of a Wendy Lite version that cannot be built.
	versionHint string

	// simulator is the profile of the simulator that the firmware is built
	// for (see createLiteSimulator). The values then come from the simulator
	// section of the master configuration (litefirmware.ConfigureSimulator), attrs and
	// required are not used, nothing is asked, and the answers of the last
	// install are neither used nor replaced.
	simulator string
	// out and errOut default to stdout and stderr. Verbose builds
	// forward the subprocess streams separately.
	out          io.Writer
	errOut       io.Writer
	captureBuild bool
	verbose      bool
	// beforeBuild gathers provisioning after the configurator questions.
	// Its result requests an enrollment capability check on the built firmware.
	beforeBuild func(defaults []string) (enroll bool, err error)
}

// output returns the writer of the build output.
func (o liteBuildOptions) output() io.Writer {
	if o.out == nil {
		return os.Stdout
	}
	return o.out
}

// parseBuildAttrs reads the --build-attr flags: NAME=VALUE, each name once.
// The names and values are checked against the master configuration later,
// when it is cloned.
func parseBuildAttrs(items []string) (map[string]string, error) {
	attrs := map[string]string{}
	for _, item := range items {
		name, value, found := strings.Cut(item, "=")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		switch {
		case !found || name == "":
			return nil, usageErrorf("--build-attr %q: expected NAME=VALUE", item)
		case value == "":
			return nil, usageErrorf("--build-attr %s: give a value", name)
		}
		if _, ok := attrs[name]; ok {
			return nil, usageErrorf("--build-attr %s is given twice", name)
		}
		attrs[name] = value
	}
	return attrs, nil
}

// liteBuildIgnoredFlags are the install flags that the Wendy Lite build
// does not use: it builds the firmware and flashes it over USB.
var liteBuildIgnoredFlags = []string{"pr", "driver", "binary", "drive", "storage", "rootfs-only", "no-bmap", "yes-overwrite-internal"}

// checkLiteBuildFlags refuses, before anything is fetched, --build-attr
// for an install that is not the Wendy Lite build, and positional
// arguments or incompatible flags with --device-type esp32.
func checkLiteBuildFlags(cmd *cobra.Command, deviceType string, positional, buildAttrs bool) error {
	if deviceType != liteBuildDeviceType {
		if buildAttrs && (deviceType != "" || positional) {
			return usageErrorf("--build-attr applies only to --device-type %s", liteBuildDeviceType)
		}
		return nil
	}
	if positional {
		return usageErrorf("--device-type %s cannot be combined with positional [image] [drive]", liteBuildDeviceType)
	}
	// Without a terminal, root turns JSON on by itself: only an explicit
	// --json is refused.
	if cmd.Root().PersistentFlags().Changed("json") && jsonOutput {
		return usageErrorf("--device-type %s does not support --json", liteBuildDeviceType)
	}
	var ignored []string
	for _, name := range liteBuildIgnoredFlags {
		if cmd.Flags().Changed(name) {
			ignored = append(ignored, "--"+name)
		}
	}
	if len(ignored) > 0 {
		return usageErrorf("--device-type %s builds Wendy Lite and flashes it over USB: remove %s", liteBuildDeviceType, strings.Join(ignored, ", "))
	}
	return nil
}

// liteBuildGiven returns the configurator values of the --build-attr flags
// (attrs), checked against the master configuration m, and the required
// values that m accepts and attrs does not name.
func liteBuildGiven(m *litebuild.Model, attrs, required map[string]string) (map[string]any, error) {
	given := map[string]any{}
	for name, text := range required {
		if _, ok := attrs[name]; ok {
			continue
		}
		if value, err := m.ParseValue(name, text); err == nil && value != nil {
			given[name] = value
		}
	}
	for _, name := range slices.Sorted(maps.Keys(attrs)) {
		value, err := m.ParseValue(name, attrs[name])
		if err != nil {
			if m.Attributes[name] == nil {
				names := make([]string, len(m.Order))
				for i, a := range m.Order {
					names[i] = a.Name
				}
				return nil, usageErrorf("--build-attr %s=%s: %v (attributes: %s)", name, attrs[name], err, strings.Join(names, ", "))
			}
			return nil, usageErrorf("--build-attr %s=%s: %v", name, attrs[name], err)
		}
		given[name] = value
	}
	return given, nil
}

// noTerminalPrompter answers no question: without a terminal, every
// question needs a --build-attr flag.
type noTerminalPrompter struct {
	liteprompt.TUIPrompter // for Info
}

func (p *noTerminalPrompter) Select(q litebuild.Question) (int, error) {
	return 0, noTerminalQuestion(q)
}

func (p *noTerminalPrompter) Confirm(q litebuild.Question) (bool, error) {
	return false, noTerminalQuestion(q)
}

func (p *noTerminalPrompter) Text(q litebuild.Question, _ func(string) error) (string, error) {
	return "", noTerminalQuestion(q)
}

// noTerminalQuestion is the error of a question without a terminal: it
// names the flag that answers it, with the allowed values.
func noTerminalQuestion(q litebuild.Question) error {
	if len(q.Options) == 0 {
		return usageErrorf("no terminal to ask %q: pass --build-attr %s=<value>", q.Attr.Title(), q.Attr.Name)
	}
	keys := make([]string, len(q.Options))
	for i, v := range q.Options {
		keys[i] = q.Attr.Key(v)
	}
	return usageErrorf("no terminal to ask %q: pass --build-attr %s=<value> (allowed: %s)", q.Attr.Title(), q.Attr.Name, strings.Join(keys, ", "))
}

// liteBuildPickerItem is the install picker entry of runLiteBuild.
func liteBuildPickerItem() tui.PickerItem {
	return tui.PickerItem{
		Name:        "ESP32 platform",
		Description: "Build Wendy Lite for your board and flash it",
		Section:     "Wendy Lite",
		// Before the "1_lite_<target>" entries: first in its tab.
		SortKey: "1_lite_0_build",
		Value:   liteBuildValue,
	}
}

// Seams for tests.
var (
	runLiteBuildFn = runLiteBuild

	// buildLiteFirmwareFn builds firmware for a board or simulator.
	buildLiteFirmwareFn = buildLiteFirmware

	// fetchLiteCatalog returns the boards with published firmware and their
	// targets: a catalog entry with no build yet would otherwise reach the
	// picker and fail immediately after selection, and a target with no
	// board would lead to an empty second picker. The firmware list is in the
	// master manifest, which a ctx from withMainManifestMemo does not
	// download twice.
	fetchLiteCatalog = func(ctx context.Context, nightly bool) ([]WendyLiteBoard, []WendyLiteTarget) {
		boards, err := WendyLiteBoardsWithFirmware(ctx, nightly)
		if err != nil {
			log.Printf("WARNING: could not fetch Wendy Lite board catalog: %v", err)
		}
		targets, err := WendyLiteTargets()
		if err != nil {
			log.Printf("WARNING: could not fetch Wendy Lite target catalog: %v", err)
		}
		boardTargets := make(map[string]bool, len(boards))
		for _, b := range boards {
			boardTargets[b.Target] = true
		}
		var withBoards []WendyLiteTarget
		for _, t := range targets {
			if boardTargets[t.Name] {
				withBoards = append(withBoards, t)
			}
		}
		return boards, withBoards
	}

	// liteBuildRoot returns the cache folder of the Wendy Lite build: the
	// build folders (see litebuild.PrepareSources), the answers and the
	// lock.
	liteBuildRoot = litefirmware.CacheRoot

	// liteBuildAnswersPath returns the file that keeps the configurator
	// answers between runs.
	liteBuildAnswersPath = func() (string, error) {
		root, err := liteBuildRoot()
		if err != nil {
			return "", err
		}
		return filepath.Join(root, "answers.json"), nil
	}
)

// runLiteBuild collects the first-boot settings before the toolchain install
// and firmware build. The Wi-Fi credentials stay in memory until flashing.
func runLiteBuild(ctx context.Context, o liteBuildOptions) error {
	interactive := isInteractiveTerminal()
	// In a terminal, JSON is on only with an explicit --json (see
	// startInstallSession). Without one, root turns it on by itself, and
	// checkLiteBuildFlags refuses an explicit --json.
	if interactive && jsonOutput {
		return usageErrorf("the Wendy Lite build does not support --json")
	}

	var prov *liteProvisioning
	var payload []byte
	o.beforeBuild = func(defaults []string) (bool, error) {
		preOpts := o.preOpts
		if liteinstall.DefaultsDisableEnrollment(defaults) {
			switch preOpts.mode {
			case preEnrollForced, preEnrollChosen:
				return false, liteinstall.ErrCannotEnroll
			case preEnrollAuto:
				preOpts.mode = preEnrollSkip
			}
		}
		var err error
		prov, err = resolveLiteProvisioning(ctx, o.wifi, o.deviceName, preOpts)
		if err != nil {
			return false, err
		}
		payload, err = wendyConfPayload(prov.conf)
		if err != nil {
			return false, fmt.Errorf("serializing device config: %w", err)
		}
		return prov.auth != nil, nil
	}
	o.captureBuild = true
	fw, err := buildLiteFirmwareFn(ctx, o)
	if err != nil {
		return err
	}
	if err := fw.img.SetPartition("wendy_conf", payload); err != nil {
		return fmt.Errorf("writing config to firmware image: %w", err)
	}
	fmt.Printf("\nBuilt Wendy Lite %s for the %s.\n", fw.src, chipModelName(fw.chip))

	port, board, err := detectLiteInstallPort(o.board, interactive)
	if err != nil {
		return err
	}
	if err := checkLiteInstallPort(port, prov); err != nil {
		return err
	}
	if fw.companion != nil && port.Transport != discovery.SerialTransportNativeUSB {
		return fmt.Errorf("this firmware includes an ESP-Hosted companion update. Connect the P4's native USB port to install both images")
	}
	// No version: the device reports the version it was built with.
	return flashLiteImage(ctx, fw.img, fw.chip, port, board, prov, "", fw.companion)
}

// liteFirmware is a Wendy Lite build: the merged flash image, without the
// wendy_conf partition, and the ESP-NOW companion of the board.
type liteFirmware struct {
	img  *EspFlashImage
	chip chipModel
	src  litebuild.Source
	// companion is the firmware of the board's radio chip, which the device
	// installs; nil when the board has none.
	companion *liteCompanionDownload
}

// buildLiteFirmware returns the merged image and releases the build cache before flashing.
func buildLiteFirmware(ctx context.Context, o liteBuildOptions) (_ *liteFirmware, retErr error) {
	out := o.output()
	interactive := isInteractiveTerminal()

	if err := ensureLiteBuildEIM(ctx, interactive || o.simulator == ""); err != nil {
		return nil, err
	}

	if err := litebuild.CheckGit(); err != nil {
		return nil, err
	}
	dir, src, release, err := openLiteBuildFolder(ctx, out, espidftoolchain.WendyLiteGitURL, o.nightly, o.version)
	if err != nil {
		return nil, o.withVersionHint(err)
	}
	defer release()

	// Questions, from the master configuration of the folder: the code that
	// is built.
	model, err := litebuild.LoadFile(litebuild.MasterConfPath(dir))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, o.withVersionHint(liteBuildIncompatible(src))
	case litebuild.IsConfigError(err):
		return nil, o.withVersionHint(&liteBuildIncompatibleError{src: src, err: err})
	case err != nil:
		return nil, err
	}
	if o.simulator != "" {
		fmt.Fprintln(out)
		img, err := litefirmware.BuildSimulator(ctx, dir, model, src, o.simulator, &liteprompt.TUIPrompter{Out: os.Stderr}, litefirmware.CompileOptions{Out: out, RunCommand: runLiteBuildCommand})
		if err != nil {
			return nil, err
		}
		return &liteFirmware{img: img, chip: chipESP32C6, src: src}, nil
	}
	result, err := o.configure(model, out, interactive)
	if err != nil {
		return nil, err
	}
	build, err := litefirmware.Steps(model, result)
	if err != nil {
		return nil, err
	}
	// Before the questions of the device configuration and the long build.
	if err := liteinstall.CheckCompanionHost(liteBuildGOOS, build.CompanionIDF); err != nil {
		return nil, err
	}
	chip, err := chipModelForTarget(build.Chip)
	if err != nil {
		return nil, err
	}
	if err := litefirmware.WriteConfig(dir, model, result); err != nil {
		return nil, err
	}

	enroll := false
	if o.beforeBuild != nil {
		enroll, err = o.beforeBuild(result.Solution.Sdkconfig)
		if err != nil {
			return nil, err
		}
	}

	if o.captureBuild {
		console := out
		file, err := buildlog.Create(func(err error) {
			fmt.Fprintln(console, tui.WarningMessage(err.Error()))
		})
		if err != nil {
			return nil, fmt.Errorf("creating Wendy Lite build log: %w", err)
		}
		if o.errOut == nil {
			o.errOut = os.Stderr
		}
		capture := processoutput.New(console, o.errOut, file, o.verbose, tui.Dim)
		out = capture
		defer func() {
			retErr = finishLiteBuildLog(ctx, console, o.errOut, capture, file, retErr)
		}()
	}
	img, err := build.Compile(ctx, dir, model.BuildProfile(result.Inputs), litefirmware.CompileOptions{
		Out: out, Enroll: enroll, RunCommand: runLiteBuildCommand,
		EnsureToolchain: func(ctx context.Context, toolchain espidftoolchain.EIMToolchain, out io.Writer) error {
			return ensureLiteEIMToolchain(ctx, toolchain, out, interactive)
		},
	})
	if err != nil {
		return nil, err
	}
	fw := &liteFirmware{img: img, chip: chip, src: src}
	if build.CompanionIDF != "" {
		// After the main build: it fetches the ESP-Hosted sources that the
		// companion build uses.
		fw.companion, err = buildLiteCompanion(ctx, out, dir, build.CompanionIDF, interactive)
		if err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return fw, nil
}

func finishLiteBuildLog(ctx context.Context, console, stderr io.Writer, capture *processoutput.Capture, file *os.File, err error) error {
	interrupted := errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled)
	if interrupted {
		err = liteBuildInterrupted{logPath: file.Name()}
	}
	if captureErr := capture.Finish(err != nil && !interrupted); captureErr != nil {
		err = errors.Join(err, fmt.Errorf("Wendy Lite build log: %w", captureErr))
	}
	if logErr := buildlog.Finish(file, err == nil, func(err error) {
		fmt.Fprintln(console, tui.WarningMessage(err.Error()))
	}); logErr != nil {
		err = errors.Join(err, fmt.Errorf("finalizing Wendy Lite build log: %w", logErr))
	}
	if err != nil && !interrupted {
		fmt.Fprintln(stderr, liteBuildLogHint(file.Name()))
	}
	return err
}

func liteBuildLogHint(path string) string {
	return "For more details, see the full log at " + path
}

type liteBuildInterrupted struct {
	logPath string
}

func (e liteBuildInterrupted) Error() string {
	return "Operation interrupted\n" + liteBuildLogHint(e.logPath)
}

func (e liteBuildInterrupted) CLIMessage() string { return e.Error() }

func (e liteBuildInterrupted) Unwrap() error { return context.Canceled }

func (e liteBuildInterrupted) NextSteps() []string { return []string{liteBuildLogHint(e.logPath)} }

// liteBuildGOOS is the operating system of the build; tests replace it.
var liteBuildGOOS = runtime.GOOS

// Where buildLiteCompanion works, in the build folder of a wendy-lite commit.
const (
	liteCompanionFolder  = "espnow-companion"
	liteCompanionStaging = "staging"       // build.sh's staging folder, kept for debugging
	liteCompanionImage   = "companion.bin" // the image, kept for the next build
	liteCompanionBuildID = "companion.id"  // its build ID, written last
	// liteCompanionScript builds the companion; its source is the
	// ESP-Hosted component that the main build fetched.
	liteCompanionScript = "tools/espnow-companion/build.sh"
	liteCompanionSource = "managed_components/espressif__esp_hosted"
)

// buildLiteCompanion returns the ESP-NOW companion firmware of the wendy-lite
// checkout in dir: the firmware of the board's radio chip, which
// flashLiteImage installs through the host after flashing it. It builds it
// with tools/espnow-companion/build.sh in ESP-IDF eimVersion, after the main
// build, which fetches its ESP-Hosted sources. The companion depends only on
// the commit, so a build stays in the build folder, outside build/, and the
// next build of the commit reuses it.
//
// build.sh does not choose an ESP-IDF version: it refuses to run unless the
// active one is the version it names, which espnow_companion_idf must match.
func buildLiteCompanion(ctx context.Context, out io.Writer, dir, eimVersion string, interactive bool) (*liteCompanionDownload, error) {
	folder := filepath.Join(dir, liteCompanionFolder)
	if companion, err := readLiteCompanion(folder); err == nil {
		fmt.Fprintf(out, "\nReusing the ESP-NOW companion firmware %s of the build folder.\n", companion.companion.BuildID)
		return companion, nil
	}

	// build.sh refuses a staging folder that an earlier build made.
	if err := os.RemoveAll(folder); err != nil {
		return nil, fmt.Errorf("removing the ESP-NOW companion folder: %w", err)
	}
	staging := filepath.Join(liteCompanionFolder, liteCompanionStaging)
	if err := runLiteCompanionBuildFn(ctx, out, dir, eimVersion, staging, interactive); err != nil {
		return nil, err
	}

	built := filepath.Join(dir, staging, "slave", "build")
	// The version of the image, which the companion reports.
	buildID, err := readLiteCompanionVersion(filepath.Join(built, "config", "sdkconfig.json"))
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(built, "network_adapter.bin"))
	if err != nil {
		return nil, fmt.Errorf("reading the ESP-NOW companion firmware: %w", err)
	}
	if err := os.WriteFile(filepath.Join(folder, liteCompanionImage), data, 0o644); err != nil {
		return nil, err
	}
	// Last: the ID marks a complete build.
	if err := os.WriteFile(filepath.Join(folder, liteCompanionBuildID), []byte(buildID+"\n"), 0o644); err != nil {
		return nil, err
	}
	return newLiteCompanion(buildID, data), nil
}

// runLiteCompanionBuildFn installs ESP-IDF eimVersion when it is missing,
// then runs build.sh in dir, with staging (relative to dir) as its staging
// folder; tests replace it.
var runLiteCompanionBuildFn = func(ctx context.Context, out io.Writer, dir, eimVersion, staging string, interactive bool) error {
	fmt.Fprintln(out)
	toolchain := espidftoolchain.EIMToolchain{Version: eimVersion, Target: "esp32c6"}
	if err := ensureLiteEIMToolchain(ctx, toolchain, out, interactive); err != nil {
		return err
	}
	if capture, ok := out.(*processoutput.Capture); ok {
		capture.StartStep("Building Wendy Lite ESP-NOW companion...")
	}
	args := []string{liteCompanionSource, staging}
	cmd := espidftoolchain.EIMScriptCommandContext(ctx, eimVersion, liteCompanionScript, args...)
	if err := runLiteEIMCommand(ctx, out, dir, cmd, eimVersion, liteCompanionScript, args); err != nil {
		return fmt.Errorf("%s: %w", liteCompanionScript, err)
	}
	return nil
}

// readLiteCompanion returns the companion that an earlier build kept in
// folder, and an error when there is none.
func readLiteCompanion(folder string) (*liteCompanionDownload, error) {
	id, err := os.ReadFile(filepath.Join(folder, liteCompanionBuildID))
	if err != nil {
		return nil, err
	}
	buildID := strings.TrimSpace(string(id))
	if buildID == "" {
		return nil, fmt.Errorf("%s is empty", liteCompanionBuildID)
	}
	data, err := os.ReadFile(filepath.Join(folder, liteCompanionImage))
	if err != nil {
		return nil, err
	}
	return newLiteCompanion(buildID, data), nil
}

// readLiteCompanionVersion returns APP_PROJECT_VER of the sdkconfig.json of
// the companion build: build.sh sets it to the build ID.
func readLiteCompanionVersion(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading the ESP-NOW companion configuration: %w", err)
	}
	var sdkconfig struct {
		Version string `json:"APP_PROJECT_VER"`
	}
	if err := json.Unmarshal(data, &sdkconfig); err != nil {
		return "", fmt.Errorf("reading %s: %w", path, err)
	}
	if sdkconfig.Version == "" {
		return "", fmt.Errorf("%s has no APP_PROJECT_VER", path)
	}
	return sdkconfig.Version, nil
}

// newLiteCompanion returns the companion image of a local build, for
// installLiteCompanion.
func newLiteCompanion(buildID string, data []byte) *liteCompanionDownload {
	return &liteCompanionDownload{
		companion: &firmwareCompanion{BuildID: buildID, SizeBytes: int64(len(data))},
		data:      data,
	}
}

// ensureLiteBuildEIM checks that EIM is installed, and offers to install it
// when it is not and offer is true.
func ensureLiteBuildEIM(ctx context.Context, offer bool) error {
	err := espidftoolchain.CheckEIM(ctx)
	if !errors.Is(err, espidftoolchain.ErrEIMNotInstalled) || !offer {
		return err
	}
	installed, installErr := installMissingEIM(ctx, false)
	if installErr != nil {
		return installErr
	}
	if !installed {
		return err
	}
	return nil
}

// openLiteBuildFolder adds terminal warnings and CLI-specific version guidance.
func openLiteBuildFolder(ctx context.Context, out io.Writer, url string, nightly bool, version string) (string, litebuild.Source, func(), error) {
	root, err := liteBuildRoot()
	if err != nil {
		return "", litebuild.Source{}, nil, err
	}
	warn := func(format string, args ...any) {
		fmt.Fprintln(os.Stderr, tui.WarningMessage(fmt.Sprintf(format, args...)))
	}
	dir, src, release, err := litefirmware.OpenFolder(ctx, root, out, warn, url, nightly, version)
	var bad *litefirmware.IncompatibleError
	if errors.As(err, &bad) {
		err = &liteBuildIncompatibleError{src: bad.Source, err: bad.Err}
	}
	return dir, src, release, err
}

// liteBuildIncompatibleError is the error of a Wendy Lite version that this
// CLI cannot build: it has no master configuration (err is nil), or one that
// this CLI does not load (err, a litebuild.IsConfigError error). hint says
// what to do instead; the default names --version.
type liteBuildIncompatibleError struct {
	src  litebuild.Source
	err  error
	hint string
}

func (e *liteBuildIncompatibleError) Error() string {
	hint := e.hint
	if hint == "" {
		hint = "Specify a Wendy Lite version with --version"
	}
	// "Update the CLI or specify a Wendy Lite version with --version"
	orHint := strings.ToLower(hint[:1]) + hint[1:]
	var confErr *litebuild.ConfError
	switch {
	case litebuild.NewerFormat(e.err):
		return fmt.Sprintf("Wendy Lite %s needs a newer version of the CLI. Update the CLI or %s", e.src, orHint)
	case errors.As(e.err, &confErr):
		// The CLI cannot tell which side is older.
		return fmt.Sprintf("Wendy Lite %s is not compatible with this version of the CLI. Verify that the CLI is up-to-date or %s", e.src, orHint)
	}
	return fmt.Sprintf("Wendy Lite %s is not compatible with this version of the CLI. %s", e.src, hint)
}

func (e *liteBuildIncompatibleError) Unwrap() error { return e.err }

// liteBuildIncompatible is the error of a Wendy Lite version without master
// configuration.
func liteBuildIncompatible(src litebuild.Source) error {
	return &liteBuildIncompatibleError{src: src}
}

// withVersionHint returns err, or, when o.versionHint is set and err is (or
// wraps) a liteBuildIncompatible error, that error with o.versionHint.
func (o liteBuildOptions) withVersionHint(err error) error {
	var incompatible *liteBuildIncompatibleError
	if o.versionHint != "" && errors.As(err, &incompatible) {
		return &liteBuildIncompatibleError{src: incompatible.src, err: incompatible.err, hint: o.versionHint}
	}
	return err
}

// runLiteBuildCommand runs name in dir, in the environment of the ESP-IDF
// version (an eim name), writing both streams to the capture when enabled.
func runLiteBuildCommand(ctx context.Context, out io.Writer, dir, version, name string, args ...string) error {
	return runLiteEIMCommand(ctx, out, dir, espidftoolchain.EIMCommandContext(ctx, version, name, args...), version, name, args)
}

// runLiteEIMCommand runs cmd, an eim run command of name and args, in dir.
func runLiteEIMCommand(ctx context.Context, out io.Writer, dir string, cmd *exec.Cmd, version, name string, args []string) error {
	cmd.Dir = dir
	message := fmt.Sprintf("Running in ESP-IDF %s: %s %s", version, name, strings.Join(args, " "))
	if capture, ok := out.(*processoutput.Capture); ok {
		fmt.Fprintln(capture, message)
		cmd.Env = append(cmd.Environ(), "PYTHONUNBUFFERED=1")
		return capture.Run(ctx, cmd)
	}
	fmt.Fprintf(out, "\n%s\n", tui.Dim(message))
	cmd.Stdout = out
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (o liteBuildOptions) configure(model *litebuild.Model, out io.Writer, interactive bool) (*litebuild.Result, error) {
	configurator, err := litebuild.NewConfigurator(model, nil)
	if err != nil {
		return nil, err
	}
	configurator.Given, err = liteBuildGiven(model, o.attrs, o.required)
	if err != nil {
		return nil, err
	}
	answersPath, answersErr := liteBuildAnswersPath()
	// Without a terminal, the answers of the last run are not used: the
	// result depends only on the command line.

	if answersErr == nil && interactive {
		configurator.Previous = litebuild.LoadAnswers(model, answersPath)
	}
	var prompter litebuild.Prompter = &liteprompt.TUIPrompter{In: os.Stdin, Out: os.Stderr}
	if !interactive {
		prompter = &noTerminalPrompter{liteprompt.TUIPrompter{Out: os.Stderr}}
	}
	fmt.Fprintln(out)
	result, err := configurator.Run(prompter)
	if errors.Is(err, tui.ErrCancelled) {
		return nil, ErrUserCancelled
	}
	var givenErr *litebuild.GivenError
	if errors.As(err, &givenErr) {
		if _, ok := o.attrs[givenErr.Name]; ok {
			return nil, usageErrorf("--build-attr %v", err)
		}
		return nil, fmt.Errorf("Wendy Lite cannot be built for this board: %w", err)
	}
	if err != nil {
		return nil, err
	}
	if answersErr == nil {
		answersErr = litebuild.SaveAnswers(model, answersPath, configurator.Previous, result.Inputs)
	}
	if answersErr != nil {
		fmt.Fprintln(os.Stderr, tui.WarningMessage(fmt.Sprintf("The answers are not saved for the next run: %v", answersErr)))
	}
	return result, nil
}
