package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/cli/buildlog"
	"github.com/wendylabsinc/wendy/go/internal/cli/espidftoolchain"
	"github.com/wendylabsinc/wendy/go/internal/cli/litebuild"
	"github.com/wendylabsinc/wendy/go/internal/cli/processoutput"
	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
)

// buildLiteApp runs the build of an ESP-IDF app and shows it as the Wendy
// Lite build of wendy install: one line of progress, or everything when
// verbose is set, and the errors and the path of the full log when it fails.
// No log is reported or kept when there is no build to look into: no command
// ran, the user said no to a project change, or a newer change replaced the
// build of a watch session.
func buildLiteApp(ctx context.Context, verbose, watch bool, build func(out *processoutput.Capture) (*providers.BuiltApp, error)) (_ *providers.BuiltApp, retErr error) {
	warn := func(err error) { fmt.Fprintln(os.Stderr, tui.WarningMessage(err.Error())) }
	file, err := buildlog.Create(warn)
	if err != nil {
		return nil, fmt.Errorf("creating Wendy Lite build log: %w", err)
	}
	capture := processoutput.New(os.Stdout, os.Stderr, file, verbose, tui.Dim)
	defer func() {
		if !capture.Started() || errors.Is(retErr, ErrUserCancelled) || watch && ctx.Err() != nil {
			if err := errors.Join(capture.Finish(false), buildlog.Finish(file, true, warn)); err != nil {
				warn(fmt.Errorf("Wendy Lite build log: %w", err))
			}
			return
		}
		retErr = finishLiteBuildLog(ctx, os.Stdout, os.Stderr, capture, file, retErr)
	}()
	// Keep preparation out of the log so early checks don't mark it as started.
	fmt.Println("Preparing native app build...")
	return build(capture)
}

// liteBuildRepair returns the repair that offers to fix what a failed
// build reports, or nil when err is not one that a repair fixes. kind names
// the repair, so that buildWithLiteRepairs runs each one at most once. A repair
// reports whether the build should run again; a user who says no to a
// project change gets ErrUserCancelled. out is the output of the build.
//
// The repairs follow the order of the checks of an ESP-IDF build for Wendy
// Lite: EIM, sdkconfig.defaults.wendy, the SDKCONFIG_DEFAULTS of
// CMakeLists.txt, the wendy_core version, the ESP-IDF build cache, then the
// wendy_core component.
func liteBuildRepair(err error, projectPath string, out io.Writer, assumeYes bool) (kind string, repair func(context.Context) (bool, error)) {
	var appDefaults *providers.LiteAppDefaultsError
	var defaultsList *providers.MissingSdkconfigDefaultsListError
	var coreVersion *providers.WendyCoreVersionError
	var missingCore *providers.MissingWendyCoreError
	var idfChanged *providers.IDFVersionChangedError
	var pythonChanged *providers.IDFPythonChangedError
	var broken *espidftoolchain.BrokenEIMToolchainError
	switch {
	case errors.Is(err, espidftoolchain.ErrEIMNotInstalled):
		return "eim", func(ctx context.Context) (bool, error) {
			return installMissingEIM(ctx, assumeYes)
		}
	case errors.As(err, &broken):
		return "ESP-IDF reinstall", func(ctx context.Context) (bool, error) {
			return offerEIMReinstall(ctx, out, broken, isInteractiveTerminal())
		}
	case errors.As(err, &appDefaults):
		return "app defaults", func(ctx context.Context) (bool, error) {
			return true, setupLiteAppDefaults(ctx, projectPath, appDefaults, assumeYes)
		}
	case errors.As(err, &defaultsList):
		return "defaults list", func(context.Context) (bool, error) {
			return true, setupSdkconfigDefaultsList(projectPath, assumeYes)
		}
	case errors.As(err, &coreVersion):
		return "wendy_core version", func(context.Context) (bool, error) {
			return true, setupWendyCoreVersion(projectPath, coreVersion, assumeYes)
		}
	case errors.As(err, &idfChanged):
		return "ESP-IDF build cache", func(ctx context.Context) (bool, error) {
			reason := fmt.Sprintf("Your native app’s build folder was configured with ESP-IDF %s, but your device uses ESP-IDF %s.", idfChanged.Configured, idfChanged.Version)
			return true, cleanBuildForIDF(ctx, projectPath, idfChanged.Toolchain, reason, assumeYes)
		}
	case errors.As(err, &pythonChanged):
		return "ESP-IDF build cache", func(ctx context.Context) (bool, error) {
			return true, cleanBuildForIDF(ctx, projectPath, pythonChanged.Toolchain, "The ESP-IDF Python interpreter path changed.", assumeYes)
		}
	case errors.As(err, &missingCore):
		return "wendy_core", func(ctx context.Context) (bool, error) {
			return true, setupLiteProject(ctx, projectPath, missingCore, assumeYes)
		}
	}
	return "", nil
}

func ensureLiteEIMToolchain(ctx context.Context, toolchain espidftoolchain.EIMToolchain, out io.Writer, interactive bool) error {
	err := espidftoolchain.EnsureEIMToolchain(ctx, toolchain, out)
	var broken *espidftoolchain.BrokenEIMToolchainError
	if !errors.As(err, &broken) {
		return err
	}
	reinstalled, repairErr := offerEIMReinstall(ctx, out, broken, interactive)
	if repairErr != nil || reinstalled {
		return repairErr
	}
	return err
}

func offerEIMReinstall(ctx context.Context, out io.Writer, broken *espidftoolchain.BrokenEIMToolchainError, interactive bool) (bool, error) {
	if !interactive || ctx.Err() != nil {
		return false, ctx.Err()
	}
	if capture, ok := out.(interface {
		ShowCommandFailure()
		StartStep(string)
	}); ok {
		capture.ShowCommandFailure()
		capture.StartStep(broken.Error())
	} else {
		fmt.Fprintln(out, broken)
	}
	if !confirmFn(fmt.Sprintf("Remove and reinstall ESP-IDF %s at %s?", broken.Toolchain.Version, broken.Path)) {
		return false, nil
	}
	if err := espidftoolchain.ReinstallEIMToolchain(ctx, broken, out); err != nil {
		return false, fmt.Errorf("reinstalling ESP-IDF %s at %s: %w", broken.Toolchain.Version, broken.Path, err)
	}
	return true, nil
}

func setupLiteProject(ctx context.Context, projectPath string, missing *providers.MissingWendyCoreError, assumeYes bool) error {
	setup, err := espidftoolchain.PrepareWendyCore(projectPath, missing.Toolchain, missing.Version)
	if err != nil {
		return err
	}
	cliLogln("This project needs wendy_core to run on Wendy Lite.")
	if missing.Version != "" {
		cliLogln("Wendy will add it to main/idf_component.yml, at the Wendy Lite version of the device (%s), and initialize it first in app_main() in %s.", litebuild.ShortVersion(missing.Version), setup.SourcePath())
	} else {
		cliLogln("Wendy will add it to main/idf_component.yml and initialize it first in app_main() in %s.", setup.SourcePath())
	}
	if !assumeYes && !confirmFn("Add wendy_core and its initialization now?") {
		return ErrUserCancelled
	}
	if err := setup.Apply(ctx); err != nil {
		return fmt.Errorf("setting up wendy_core: %w", err)
	}
	cliLogln("Wendy Core configured.")
	return nil
}

// fetchMasterConfFn is a seam for tests.
var fetchMasterConfFn = litebuild.FetchMasterConf

// setupLiteAppDefaults offers to write sdkconfig.defaults.wendy for the
// Wendy Lite version and the build profile of the device: it fetches the
// master configuration of that version from the wendy-lite repository and
// solves the build profile.
func setupLiteAppDefaults(ctx context.Context, projectPath string, e *providers.LiteAppDefaultsError, assumeYes bool) error {
	const file = litebuild.AppDefaultsFile
	short := litebuild.ShortVersion(e.Version)
	question := "Update " + file + " now?"
	if e.Status.State == litebuild.AppDefaultsMissing {
		cliLogln("This project has no %s, the configuration of the Wendy Lite build on the device (Wendy Lite %s; %s).", file, short, profileText(e.Profile))
		question = "Create " + file + " now?"
	} else if e.BoardMismatch {
		cliLogln("%s needs to be regenerated to preserve the board reported by the device.", file)
	} else {
		fileVersion := "an unknown version"
		if e.Status.Version != "" {
			fileVersion = "Wendy Lite " + litebuild.ShortVersion(e.Status.Version)
		}
		cliLogln("%s is for %s (%s), but the device runs Wendy Lite %s (%s).", file, fileVersion, profileText(e.Status.Profile), short, profileText(e.Profile))
	}
	cliLogln("Wendy will write it from %s of wendy-lite %s.", litebuild.MasterConfFile, short)
	if _, err := os.Stat(filepath.Join(projectPath, "sdkconfig")); err == nil {
		cliLogln("The build then generates sdkconfig again and keeps the current one as sdkconfig.old.")
	}
	if !assumeYes && !confirmFn(question) {
		return ErrUserCancelled
	}

	model, err := fetchMasterConfFn(ctx, espidftoolchain.WendyLiteGitURL, espidftoolchain.WendyLiteGitRef(e.Version), cliLogln)
	if err != nil {
		return err
	}
	text, err := litebuild.AppDefaultsText(model, e.Version, e.Profile, e.Target)
	if err != nil {
		return fmt.Errorf("writing %s: %w", file, err)
	}
	if err := os.WriteFile(filepath.Join(projectPath, file), []byte(text), 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", file, err)
	}
	cliLogln("%s written.", file)
	return nil
}

// profileText returns a build profile on one line, for the messages.
func profileText(profile string) string {
	var parts []string
	for _, line := range strings.Split(profile, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			parts = append(parts, line)
		}
	}
	if len(parts) == 0 {
		return "no build profile"
	}
	return strings.Join(parts, ", ")
}

// setupSdkconfigDefaultsList offers to make CMakeLists.txt list
// sdkconfig.defaults.wendy in SDKCONFIG_DEFAULTS, and to create the
// sdkconfig.defaults that the list names when the project has none.
func setupSdkconfigDefaultsList(projectPath string, assumeYes bool) error {
	setup, err := espidftoolchain.PrepareSdkconfigDefaultsList(projectPath)
	if err != nil || setup == nil {
		return err
	}
	var question string
	if setup.AddsLine() {
		cliLogln("The build must use %s: Wendy will add this line to CMakeLists.txt, before include($ENV{IDF_PATH}/tools/cmake/project.cmake):", litebuild.AppDefaultsFile)
		cliLogln("  %s", setup.AddedLine())
		question = "Add it to CMakeLists.txt now?"
	}
	if setup.CreateDefaults {
		cliLogln("SDKCONFIG_DEFAULTS also names sdkconfig.defaults, which this project does not have: Wendy will create it with a comment line.")
		question = "Create sdkconfig.defaults now?"
		if setup.AddsLine() {
			question = "Add the line to CMakeLists.txt and create sdkconfig.defaults now?"
		}
	}
	if !assumeYes && !confirmFn(question) {
		return ErrUserCancelled
	}
	if err := setup.Apply(); err != nil {
		return err
	}
	cliLogln("SDKCONFIG_DEFAULTS configured.")
	return nil
}

// setupWendyCoreVersion offers to pin the wendy_core dependency to the
// Wendy Lite version of the device.
func setupWendyCoreVersion(projectPath string, e *providers.WendyCoreVersionError, assumeYes bool) error {
	setup, _, err := espidftoolchain.PrepareWendyCoreVersion(projectPath, e.Version)
	if err != nil || setup == nil {
		return err
	}
	short := litebuild.ShortVersion(e.Version)
	cliLogln("main/idf_component.yml uses %s of wendy_core, but the device runs Wendy Lite %s.", providers.WendyCoreVersionText(setup.Current), short)
	cliLogln("Wendy will set version: %q in the wendy_core dependency of main/idf_component.yml, and rebuild dependencies.lock. Other dependencies in dependencies.lock may be updated as well.", setup.Version)
	if !assumeYes && !confirmFn("Update main/idf_component.yml and rebuild dependencies.lock now?") {
		return ErrUserCancelled
	}
	if err := setup.Apply(); err != nil {
		return err
	}
	cliLogln("wendy_core dependency changed.")
	return nil
}

// cleanBuildForIDF offers to reset the build folder with the active toolchain.
func cleanBuildForIDF(ctx context.Context, projectPath string, toolchain *espidftoolchain.ProjectToolchain, reason string, assumeYes bool) error {
	cliLogln("%s", reason)
	cliLogln("Wendy will clean your native app’s build folder with idf.py fullclean.")
	cliLogln("The next build will reconfigure the app.")
	if !assumeYes && !confirmFn("Clean your native app’s build folder now?") {
		return ErrUserCancelled
	}
	if err := toolchain.Run(ctx, projectPath, "fullclean"); err != nil {
		return fmt.Errorf("idf.py fullclean: %w", err)
	}
	cliLogln("Native app build folder cleaned.")
	return nil
}

// Seams so tests never run Homebrew or depend on the host's eim.
var (
	eimLookPathFn = exec.LookPath
	installEIMFn  = func(ctx context.Context) error {
		return brewInstallWithSpinner(ctx, espidftoolchain.EIMFormula, "Installing EIM via Homebrew...")
	}
)

// installMissingEIM offers to install eim, which ESP-IDF builds run through,
// with Homebrew. It reports false without Homebrew or when the user declines,
// leaving the build's error to name the manual install.
func installMissingEIM(ctx context.Context, assumeYes bool) (bool, error) {
	if _, err := brewLookPathFn("brew"); err != nil {
		return false, nil
	}
	if !assumeYes {
		cliLogln("ESP-IDF builds run through EIM, the ESP-IDF Installation Manager, which is not installed. Wendy can install it with `brew install %s`.", espidftoolchain.EIMFormula)
		if !confirmFn("Do you want to install EIM?") {
			return false, nil
		}
	}
	if err := installEIMFn(ctx); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if errors.Is(err, ErrUserCancelled) {
			return false, err
		}
		return false, fmt.Errorf("installing EIM via Homebrew: %w", err)
	}
	if _, err := eimLookPathFn("eim"); err != nil {
		return false, errors.New("EIM was installed via Homebrew but is not yet on PATH; " +
			"open a new terminal or run: eval \"$(brew shellenv)\"")
	}
	cliLogln("EIM installed.")
	return true, nil
}
