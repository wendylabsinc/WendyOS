package swifttoolchain

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	shared "github.com/wendylabsinc/wendy/go/internal/shared/swifttoolchain"
)

// testFileInfo is a minimal os.FileInfo implementation for statFile mocks.
type testFileInfo struct{ mode os.FileMode }

func (f testFileInfo) Name() string       { return "brew" }
func (f testFileInfo) Size() int64        { return 0 }
func (f testFileInfo) Mode() os.FileMode  { return f.mode }
func (f testFileInfo) ModTime() time.Time { return time.Time{} }
func (f testFileInfo) IsDir() bool        { return false }
func (f testFileInfo) Sys() any           { return nil }

// brewExists returns a statFile that reports the given paths as non-world-writable (mode 0755).
func brewExists(paths ...string) func(string) (os.FileInfo, error) {
	set := make(map[string]bool, len(paths))
	for _, p := range paths {
		set[p] = true
	}
	return func(name string) (os.FileInfo, error) {
		if set[name] {
			return testFileInfo{mode: 0755}, nil
		}
		return nil, fmt.Errorf("not found")
	}
}

func missingManager(t *testing.T) {
	orig := ensureVersion
	t.Cleanup(func() { ensureVersion = orig })
	ensureVersion = func(context.Context, io.Writer, io.Writer) error { return shared.ErrSwiftlyMissing }
}

func TestEnsureSwiftVersion_SwiftlyNotFound(t *testing.T) {
	missingManager(t)
	origExec := execCommandContext
	origStat := statFile
	t.Cleanup(func() {
		execCommandContext = origExec
		statFile = origStat
	})

	execCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "nonexistent-binary-that-does-not-exist")
	}
	statFile = func(name string) (os.FileInfo, error) {
		return nil, fmt.Errorf("not found")
	}

	err := EnsureSwiftVersion(context.Background(), io.Discard, io.Discard)
	if err == nil {
		t.Fatal("EnsureSwiftVersion() expected error when swiftly not found, got nil")
	}
	if !strings.Contains(err.Error(), "swiftly is required but not installed") {
		t.Errorf("expected actionable error message, got: %v", err)
	}
}

func TestEnsureSwiftVersion_SwiftlyNotFound_BrewConfirmed(t *testing.T) {
	missingManager(t)
	origExec := execCommandContext
	origStat := statFile
	origConfirm := confirmFunc
	origOS := currentOS
	origTTY := isTerminal
	t.Cleanup(func() {
		execCommandContext = origExec
		statFile = origStat
		confirmFunc = origConfirm
		currentOS = origOS
		isTerminal = origTTY
	})

	currentOS = "darwin"
	isTerminal = func() bool { return true }
	statFile = brewExists("/opt/homebrew/bin/brew")
	confirmFunc = func(question string) (bool, error) { return true, nil }

	const fakeBrew = "/opt/homebrew/bin/brew"
	var calls []string
	ensureVersion = func(context.Context, io.Writer, io.Writer) error {
		calls = append(calls, "ensure")
		if len(calls) == 1 {
			return shared.ErrSwiftlyMissing
		}
		return nil
	}
	execCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		if name != fakeBrew || strings.Join(args, " ") != "install "+brewFormula {
			t.Fatalf("unexpected command %s %v", name, args)
		}
		calls = append(calls, "brew")
		return exec.CommandContext(ctx, "true")
	}
	if err := EnsureSwiftVersion(t.Context(), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls, ",") != "ensure,brew,ensure" {
		t.Fatalf("unexpected bootstrap sequence: %v", calls)
	}
}

func TestEnsureSwiftVersion_SwiftlyNotFound_BrewDeclined(t *testing.T) {
	missingManager(t)
	origExec := execCommandContext
	origStat := statFile
	origConfirm := confirmFunc
	origOS := currentOS
	origTTY := isTerminal
	t.Cleanup(func() {
		execCommandContext = origExec
		statFile = origStat
		confirmFunc = origConfirm
		currentOS = origOS
		isTerminal = origTTY
	})

	currentOS = "darwin"
	isTerminal = func() bool { return true }
	statFile = brewExists("/opt/homebrew/bin/brew")
	confirmFunc = func(question string) (bool, error) { return false, nil }

	execCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "nonexistent-binary-that-does-not-exist")
	}

	err := EnsureSwiftVersion(context.Background(), io.Discard, io.Discard)
	if err == nil {
		t.Fatal("EnsureSwiftVersion() expected error when brew declined, got nil")
	}
	if !strings.Contains(err.Error(), "brew install") {
		t.Errorf("expected brew install hint in error message, got: %v", err)
	}
}

func TestEnsureSwiftVersion_SwiftlyNotFound_NonInteractive(t *testing.T) {
	missingManager(t)
	origExec := execCommandContext
	origStat := statFile
	origOS := currentOS
	origTTY := isTerminal
	t.Cleanup(func() {
		execCommandContext = origExec
		statFile = origStat
		currentOS = origOS
		isTerminal = origTTY
	})

	currentOS = "darwin"
	isTerminal = func() bool { return false }
	statFile = brewExists("/opt/homebrew/bin/brew")

	execCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "nonexistent-binary-that-does-not-exist")
	}

	err := EnsureSwiftVersion(context.Background(), io.Discard, io.Discard)
	if err == nil {
		t.Fatal("EnsureSwiftVersion() expected error in non-interactive mode, got nil")
	}
	if !strings.Contains(err.Error(), "brew install") {
		t.Errorf("expected brew install hint in non-interactive error message, got: %v", err)
	}
}

func TestEnsureSwiftVersion_SwiftlyNotFound_BrewFails(t *testing.T) {
	missingManager(t)
	origExec := execCommandContext
	origStat := statFile
	origConfirm := confirmFunc
	origOS := currentOS
	origTTY := isTerminal
	t.Cleanup(func() {
		execCommandContext = origExec
		statFile = origStat
		confirmFunc = origConfirm
		currentOS = origOS
		isTerminal = origTTY
	})

	currentOS = "darwin"
	isTerminal = func() bool { return true }
	statFile = brewExists("/opt/homebrew/bin/brew")
	confirmFunc = func(question string) (bool, error) { return true, nil }

	execCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		if name == "/opt/homebrew/bin/brew" {
			return exec.CommandContext(ctx, "false") // brew install fails
		}
		return exec.CommandContext(ctx, "nonexistent-binary-that-does-not-exist")
	}

	err := EnsureSwiftVersion(context.Background(), io.Discard, io.Discard)
	if err == nil {
		t.Fatal("EnsureSwiftVersion() expected error when brew install fails, got nil")
	}
	if !strings.Contains(err.Error(), "brew install") {
		t.Errorf("expected brew error message, got: %v", err)
	}
}
