// Package swifttoolchain provides terminal confirmation and product selection
// for CLI clients of the shared Swift toolchain.
package swifttoolchain

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"

	tea "github.com/charmbracelet/bubbletea"
	"golang.org/x/term"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	shared "github.com/wendylabsinc/wendy/go/internal/shared/swifttoolchain"
)

var ErrUserCancelled = errors.New("cancelled")

// macOSBrewPaths lists the canonical Homebrew installation locations on macOS,
// checked in order (Apple Silicon first, then Intel). Bypasses $PATH resolution
// to avoid executing an unexpected binary in a compromised environment.
// Security note: these paths are expected to be root-owned on a standard macOS
// installation. A TOCTOU race between stat and exec is theoretically possible
// in unusual environments (e.g. containers with world-writable /opt), but is
// considered an acceptable risk for a developer-facing CLI running as the user.
var macOSBrewPaths = []string{
	"/opt/homebrew/bin/brew", // Apple Silicon (M-series)
	"/usr/local/bin/brew",    // Intel
}

var execCommandContext = exec.CommandContext
var ensureVersion = shared.EnsureSwiftVersion
var statFile = os.Stat
var currentOS = runtime.GOOS
var isTerminal = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}
var confirmFunc = func(question string) (bool, error) {
	return tui.ConfirmDefaultYes(question)
}

func flushWriter(writer io.Writer) {
	if flusher, ok := writer.(interface{ Flush() }); ok {
		flusher.Flush()
	}
}

// EnsureSwiftVersion offers Homebrew only when the manager itself is missing.
func EnsureSwiftVersion(ctx context.Context, stdout, stderr io.Writer) error {
	if err := ensureVersion(ctx, stdout, stderr); !errors.Is(err, shared.ErrSwiftlyMissing) {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tryBrewInstallSwiftly(ctx, stdout, stderr); err != nil {
		return err
	}
	err := ensureVersion(ctx, stdout, stderr)
	if errors.Is(err, shared.ErrSwiftlyMissing) {
		return fmt.Errorf("swiftly was installed via Homebrew but is not yet available; " +
			`run: eval "$(brew shellenv)" or open a new terminal to reload your PATH`)
	}
	return err
}

// brewFormula is the tap-qualified Homebrew formula name for swiftly, pinning
// it to the official tap to reduce dependency-confusion risk.
const brewFormula = "swiftlang/swiftly/swiftly"

func tryBrewInstallSwiftly(ctx context.Context, stdout, stderr io.Writer) error {
	if currentOS != "darwin" {
		return fmt.Errorf("swiftly is required but not installed; see https://swiftlang.github.io/swiftly for installation instructions")
	}
	brewPath := ""
	for _, p := range macOSBrewPaths {
		info, err := statFile(p)
		if err != nil {
			continue
		}
		if info.Mode()&0002 != 0 {
			continue // skip world-writable paths — likely not the legitimate brew binary
		}
		brewPath = p
		break
	}
	if brewPath == "" {
		return fmt.Errorf("swiftly is required but not installed; see https://swiftlang.github.io/swiftly for installation instructions")
	}
	if !isTerminal() {
		return fmt.Errorf("swiftly is required but not installed; run: brew install %s", brewFormula)
	}
	confirmed, err := confirmFunc("swiftly is not installed. Install it now via Homebrew? (brew install " + brewFormula + ")")
	if err != nil {
		if errors.Is(err, tui.ErrCancelled) {
			return ErrUserCancelled
		}
		return fmt.Errorf("swiftly is required but not installed (prompt failed: %w); see https://swiftlang.github.io/swiftly for installation instructions", err)
	}
	if !confirmed {
		return fmt.Errorf("swiftly is required but not installed; run: brew install %s", brewFormula)
	}
	fmt.Fprintf(stdout, "Installing swiftly via Homebrew (brew install %s)...\n", brewFormula)
	flushWriter(stdout)
	cmd := execCommandContext(ctx, brewPath, "install", brewFormula)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		flushWriter(stdout)
		flushWriter(stderr)
		return fmt.Errorf("brew install %s: %w", brewFormula, err)
	}
	flushWriter(stdout)
	flushWriter(stderr)
	return nil
}

func FindSwiftProduct(dir string) (string, error) {
	return FindSwiftProductWithOptions(dir, "", false)
}

func FindSwiftProductWithOptions(dir, productOverride string, interactive bool) (string, error) {
	return findSwiftProductWithOptions(dir, productOverride, interactive, false)
}

func FindSwiftProductWithActiveSwiftOptions(dir, productOverride string, interactive bool) (string, error) {
	return findSwiftProductWithOptions(dir, productOverride, interactive, true)
}

func findSwiftProductWithOptions(dir, productOverride string, interactive, activeSwift bool) (string, error) {
	return FindRunProduct(context.Background(), dir, productOverride, interactive, activeSwift)
}

// FindRunProduct keeps manifest inspection in the deployment's cancellation scope.
func FindRunProduct(ctx context.Context, dir, productOverride string, interactive, activeSwift bool) (string, error) {
	product, err := shared.FindProduct(ctx, dir, productOverride, activeSwift)
	var ambiguous *shared.AmbiguousProductError
	if !errors.As(err, &ambiguous) {
		return product, err
	}
	if !interactive {
		return "", fmt.Errorf("%w; use --product to select one", err)
	}
	candidates := ambiguous.Candidates

	picker := tui.NewPickerWithTitle("Select a Swift product")
	p := tea.NewProgram(picker)

	go func() {
		var items []tui.PickerItem
		for _, name := range candidates {
			n := name
			items = append(items, tui.PickerItem{Name: n, Value: n})
		}
		p.Send(tui.PickerAddMsg{Items: items})
		p.Send(tui.PickerDoneMsg{})
	}()

	finalModel, err := tui.RunProgram(p)
	if err != nil {
		return "", fmt.Errorf("product picker: %w", err)
	}

	pm := finalModel.(tui.PickerModel)
	if pm.Cancelled() {
		return "", ErrUserCancelled
	}

	selected := pm.Selected()
	if selected == nil {
		return "", fmt.Errorf("no product selected")
	}

	return selected.Value.(string), nil
}
