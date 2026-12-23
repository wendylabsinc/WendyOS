package nativebuild

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/buildprocess"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
)

// ErrXcodeUnavailable reports a missing Xcode installation.
var ErrXcodeUnavailable = errors.New("xcodebuild is required but not found in PATH; install Xcode from the App Store")

// Xcode controls xcodebuild execution on the deployment host. The zero value
// uses the currently selected Xcode without prompting or changing selection.
type Xcode struct {
	Command          func(context.Context, string, ...string) *exec.Cmd
	RecoverSelection func(context.Context) error
	BuildLog         func(path string)
}

func (x Xcode) command(ctx context.Context, args ...string) *exec.Cmd {
	command := x.Command
	if command == nil {
		command = exec.CommandContext
	}
	return command(ctx, "xcodebuild", args...)
}

// Run writes the build log to .xcode/xcodebuild.log, replacing the last build.
func (x Xcode) Run(ctx context.Context, dir string, args ...string) error {
	return x.run(ctx, dir, true, args...)
}

// run is Run's implementation. allowRecovery gates a
// single retry after resolving a Command Line Tools-only xcode-select state
// (via RecoverSelection); it is false on the retry itself so a persistently
// broken selection cannot loop.
func (x Xcode) run(ctx context.Context, dir string, allowRecovery bool, args ...string) error {
	logDir := filepath.Join(dir, ".xcode")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return fmt.Errorf("creating .xcode directory: %w", err)
	}

	logPath := filepath.Join(logDir, "xcodebuild.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return fmt.Errorf("creating build log: %w", err)
	}
	defer logFile.Close()

	fmt.Fprintf(logFile, "xcodebuild %s\n%s\n\n", strings.Join(args, " "), time.Now().Format(time.RFC3339))

	if x.BuildLog != nil {
		x.BuildLog(logPath)
	}

	var stderrBuf strings.Builder
	cmd := x.command(ctx, args...)
	cmd.Dir = dir
	cmd.Stdout = logFile
	cmd.Stderr = io.MultiWriter(logFile, &stderrBuf)

	if err := buildprocess.Run(ctx, cmd); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, exec.ErrNotFound) {
			return ErrXcodeUnavailable
		}
		if allowRecovery && x.RecoverSelection != nil && looksLikeCLTOnlySelected(stderrBuf.String()) {
			if selErr := x.RecoverSelection(ctx); selErr != nil {
				return selErr
			}
			return x.run(ctx, dir, false, args...)
		}
		return fmt.Errorf("%w (see %s)", err, logPath)
	}
	return nil
}

// parseXcodeSchemes parses the JSON output of `xcodebuild -list -json` and
// returns the list of schemes. It handles both project and workspace keys.
// This is a pure function, suitable for testing without Xcode installed.
func parseXcodeSchemes(data []byte) ([]string, error) {
	var out struct {
		Project *struct {
			Schemes []string `json:"schemes"`
		} `json:"project"`
		Workspace *struct {
			Schemes []string `json:"schemes"`
		} `json:"workspace"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("parsing xcodebuild -list -json output: %w", err)
	}
	if out.Project != nil {
		return out.Project.Schemes, nil
	}
	if out.Workspace != nil {
		return out.Workspace.Schemes, nil
	}
	return nil, fmt.Errorf("xcodebuild -list -json output contained neither 'project' nor 'workspace' key")
}

// FindScheme shells out to `xcodebuild -list -json` to discover the
// available schemes in dir, then returns the single scheme found or an error.
// Multiple schemes produce an error with a hint to set "xcode.scheme" in wendy.json.
func (x Xcode) FindScheme(ctx context.Context, dir string) (string, error) {
	return x.findScheme(ctx, dir, true)
}

// findScheme is FindScheme's implementation. allowRecovery
// gates a single retry after resolving a Command Line Tools-only xcode-select
// state (via RecoverSelection); it is false on the retry itself so a
// persistently broken selection cannot loop.
func (x Xcode) findScheme(ctx context.Context, dir string, allowRecovery bool) (string, error) {
	cmd := x.command(ctx, "-list", "-json")
	cmd.Dir = dir

	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := buildprocess.Run(ctx, cmd); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(err, exec.ErrNotFound) {
			return "", ErrXcodeUnavailable
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if allowRecovery && x.RecoverSelection != nil && looksLikeCLTOnlySelected(msg) {
			if selErr := x.RecoverSelection(ctx); selErr != nil {
				return "", selErr
			}
			return x.findScheme(ctx, dir, false)
		}
		return "", fmt.Errorf("xcodebuild -list -json failed: %s: %w", msg, err)
	}
	schemes, err := parseXcodeSchemes([]byte(stdout.String()))
	if err != nil {
		return "", err
	}
	if len(schemes) == 0 {
		return "", fmt.Errorf("no schemes found in Xcode project; open the project in Xcode to create a scheme")
	}
	if len(schemes) == 1 {
		return schemes[0], nil
	}
	return "", fmt.Errorf(
		"multiple schemes found (%s); set \"xcode.scheme\" in wendy.json to specify which one to build",
		strings.Join(schemes, ", "),
	)
}

// xcodeSelectCLTMarker is the substring xcodebuild prints (via xcode-select)
// when the active developer directory is a Command Line Tools install rather
// than a full Xcode.app. CLT ships none of the project/scheme tooling the
// Xcode build path needs, so every xcodebuild invocation fails the same way
// until a full Xcode is selected.
const xcodeSelectCLTMarker = "requires Xcode, but active developer directory"

// looksLikeCLTOnlySelected reports whether xcodebuild's output indicates
// Command Line Tools (not a full Xcode.app) is the active developer directory.
func looksLikeCLTOnlySelected(output string) bool {
	return strings.Contains(output, xcodeSelectCLTMarker)
}

// findXcodeBuildProduct inspects the build products directory produced by
// `xcodebuild -configuration Release -derivedDataPath <derivedDataPath>` and
// returns the absolute path to the product and whether it is a .app bundle.
// Configuration is always Release; the products directory is:
//
//	<derivedDataPath>/Build/Products/Release/
func findXcodeBuildProduct(derivedDataPath, scheme string) (productPath string, isApp bool, err error) {
	if err := checkProductName(scheme); err != nil {
		return "", false, err
	}
	releaseDir := filepath.Join(derivedDataPath, "Build", "Products", "Release")

	// Check for a .app bundle first.
	appPath := filepath.Join(releaseDir, scheme+".app")
	if info, statErr := os.Stat(appPath); statErr == nil && info.IsDir() {
		return appPath, true, nil
	}

	// Check for a plain command-line binary.
	binPath := filepath.Join(releaseDir, scheme)
	if _, statErr := os.Stat(binPath); statErr == nil {
		return binPath, false, nil
	}

	return "", false, fmt.Errorf(
		"build product for scheme %q not found in %s (expected %s or %s)",
		scheme, releaseDir, scheme+".app", scheme,
	)
}

// xcodeEntrypoint derives the container Cmd string from the build product. For
// a plain binary it returns the filename; for a .app bundle it returns the
// macOS launcher path: <Name>.app/Contents/MacOS/<Name>.
func xcodeEntrypoint(productPath string, isAppBundle bool) string {
	name := filepath.Base(productPath)
	if isAppBundle {
		stem := strings.TrimSuffix(name, ".app")
		return name + "/Contents/MacOS/" + stem
	}
	return name
}

// BuildProject runs the Release build used by both standalone builds and
// deployments. Project settings determine architecture and signing.
func (x Xcode) BuildProject(ctx context.Context, dir, project, scheme string) error {
	if err := checkProductName(scheme); err != nil {
		return err
	}
	// As with SwiftPM, callers must trust the project and pinned dependencies.
	// These flags retain the existing noninteractive macro and plugin behavior.
	return x.Run(ctx, dir,
		"-project", project,
		"-scheme", scheme,
		"-configuration", "Release",
		"-derivedDataPath", ".xcode/",
		"-skipMacroValidation",
		"-skipPackagePluginValidation",
	)
}

func (b Builder) buildXcode(ctx context.Context, cwd string, cfg *appconfig.AppConfig) (string, []fileSyncEntry, error) {
	xp, err := projectinput.FindXcodeProject(cwd)
	if err != nil {
		return "", nil, err
	}
	if xp == "" {
		return "", nil, fmt.Errorf("no .xcodeproj directory found in %s", cwd)
	}
	var scheme string
	if cfg.Xcode != nil {
		scheme = cfg.Xcode.Scheme
	}
	if scheme == "" {
		scheme, err = b.Xcode.FindScheme(ctx, cwd)
		if err != nil {
			return "", nil, err
		}
	}
	b.Reporter.log("Building Xcode project %s (scheme: %s)...", xp, scheme)
	if err := b.Xcode.BuildProject(ctx, cwd, xp, scheme); err != nil {
		return "", nil, fmt.Errorf("xcodebuild failed: %w", err)
	}
	b.Reporter.log("Build completed.")
	productPath, isApp, err := findXcodeBuildProduct(filepath.Join(cwd, ".xcode"), scheme)
	if err != nil {
		return "", nil, err
	}
	entries, err := assembleXcodeSyncEntries(productPath, isApp, cwd, cfg)
	return xcodeEntrypoint(productPath, isApp), entries, err
}
