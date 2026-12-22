package commands

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/nativebuild"
)

func cliXcode(ctx context.Context) nativebuild.Xcode {
	return nativebuild.Xcode{
		Command:          execCommandContext,
		RecoverSelection: xcodeSelectGuidanceFn,
		BuildLog: func(string) {
			hintStyle := lipgloss.NewStyle().Foreground(tui.ColorPrimary)
			fmt.Fprintf(runProgressWriter(ctx), "\n%s\n\n", hintStyle.Render("  tail -f .xcode/xcodebuild.log"))
		},
	}
}

func findXcodeScheme(ctx context.Context, dir string) (string, error) {
	scheme, err := cliXcode(ctx).FindScheme(ctx, dir)
	return scheme, nativeBuildError(err)
}

// applicationsDir is where installedXcodeApps looks for Xcode.app bundles.
// Overridable in tests.
var applicationsDir = "/Applications"

// installedXcodeApps returns the full Xcode.app bundles found under
// applicationsDir, sorted by name. A bundle only qualifies if it actually
// ships xcodebuild (Command Line Tools and stray folders merely named
// "*.app" are excluded), so a picker built from this list never offers a
// dead end.
func installedXcodeApps() []string {
	matches, err := filepath.Glob(filepath.Join(applicationsDir, "*.app"))
	if err != nil {
		return nil
	}
	var apps []string
	for _, m := range matches {
		if _, statErr := os.Stat(filepath.Join(m, "Contents", "Developer", "usr", "bin", "xcodebuild")); statErr == nil {
			apps = append(apps, m)
		}
	}
	sort.Strings(apps)
	return apps
}

// xcodeSelectGuidanceFn is called once xcodebuild's output has matched
// looksLikeCLTOnlySelected. Declared as a var so tests can stub it without
// driving the real interactive picker/confirm/sudo flow.
var xcodeSelectGuidanceFn = xcodeSelectGuidance

// xcodeSelectGuidance is called once xcodebuild's output has matched
// looksLikeCLTOnlySelected. It explains the situation and, where possible,
// resolves it outright:
//
//   - No Xcode installed: explains that Command Line Tools alone cannot build
//     this project and points to the App Store / developer.apple.com for a
//     full install (including betas).
//   - Exactly one Xcode installed: offers to run `sudo xcode-select -s` for it.
//   - Multiple Xcodes installed (e.g. a release plus a beta): shows a picker so
//     the user can choose which one to select, then offers to run the command.
//
// A nil return means the active developer directory was fixed and the caller
// should retry its xcodebuild invocation.
func xcodeSelectGuidance(ctx context.Context) error {
	apps := installedXcodeApps()

	if len(apps) == 0 {
		return fmt.Errorf(
			"xcodebuild requires the full Xcode app, but only Command Line Tools is installed.\n" +
				"Install Xcode from the App Store (search \"Xcode\"), or download a specific version " +
				"(including betas) from https://developer.apple.com/download/all/ (requires a free Apple " +
				"Developer account), then run:\n\n" +
				"    sudo xcode-select -s /Applications/Xcode.app/Contents/Developer\n",
		)
	}

	if jsonOutput || !isInteractiveTerminal() {
		return xcodeSelectNonInteractiveErr(apps)
	}

	chosen := apps[0]
	if len(apps) > 1 {
		var err error
		chosen, err = pickXcodeAppInteractive(apps)
		if err != nil {
			return err
		}
	}

	developerDir := filepath.Join(chosen, "Contents", "Developer")
	run, err := tui.ConfirmDefaultYes(fmt.Sprintf("Select %s as the active Xcode (runs: sudo xcode-select -s)?", chosen))
	if err != nil {
		return err
	}
	if !run {
		return fmt.Errorf("run the following to continue, then re-run this command:\n\n    sudo xcode-select -s %s\n", developerDir)
	}

	selectCmd := execCommandContext(ctx, "sudo", "xcode-select", "-s", developerDir)
	selectCmd.Stdin = os.Stdin
	selectCmd.Stdout = runProgressWriter(ctx)
	selectCmd.Stderr = os.Stderr
	if err := selectCmd.Run(); err != nil {
		return fmt.Errorf("sudo xcode-select -s %s failed: %w", developerDir, err)
	}
	return nil
}

// xcodeSelectNonInteractiveErr builds the guidance error for scripts/--json
// callers, which cannot be shown a picker or a confirm prompt.
func xcodeSelectNonInteractiveErr(apps []string) error {
	if len(apps) == 1 {
		developerDir := filepath.Join(apps[0], "Contents", "Developer")
		return fmt.Errorf(
			"xcodebuild requires the full Xcode app, but the active developer directory is Command Line Tools; select it with:\n\n    sudo xcode-select -s %s\n",
			developerDir,
		)
	}
	return fmt.Errorf(
		"xcodebuild requires the full Xcode app, but the active developer directory is Command Line "+
			"Tools; found %s — select one with:\n\n    sudo xcode-select -s <path>/Contents/Developer\n",
		strings.Join(apps, ", "),
	)
}

// pickXcodeAppInteractive shows a picker over the given Xcode.app bundles
// (used when more than one is installed, e.g. a stable release plus a beta)
// and returns the one the user chose.
func pickXcodeAppInteractive(apps []string) (string, error) {
	items := make([]tui.PickerItem, 0, len(apps))
	for _, a := range apps {
		items = append(items, tui.PickerItem{Name: filepath.Base(a), Value: a})
	}
	picker := tui.NewPickerWithTitleAndColumns("Select an Xcode installation", []tui.PickerColumn{
		{
			Title:    "App",
			MinWidth: 24,
			Required: true,
			Value:    func(item tui.PickerItem) string { return item.Name },
		},
	})

	p := tea.NewProgram(picker)
	go func() {
		p.Send(tui.PickerAddMsg{Items: items})
		p.Send(tui.PickerDoneMsg{})
	}()

	finalModel, err := tui.RunProgram(p)
	if err != nil {
		return "", fmt.Errorf("picker: %w", err)
	}
	pm, ok := finalModel.(tui.PickerModel)
	if !ok {
		return "", fmt.Errorf("picker: unexpected model type %T", finalModel)
	}
	if pm.Cancelled() || pm.Selected() == nil {
		return "", ErrUserCancelled
	}
	appPath, ok := pm.Selected().Value.(string)
	if !ok {
		return "", fmt.Errorf("picker: unexpected selection value %T", pm.Selected().Value)
	}
	return appPath, nil
}

func runMacOSXcodeWithAgent(ctx context.Context, conn *grpcclient.AgentConnection, cwd string, appCfg *appconfig.AppConfig, opts runOptions) error {
	return runNativeBuild(ctx, conn, cwd, appCfg, opts, "xcode")
}
