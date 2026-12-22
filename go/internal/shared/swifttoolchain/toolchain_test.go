package swifttoolchain

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"testing"
)

func TestToolchainReleaseMetadata(t *testing.T) {
	const expectedVersion = "6.3.2"
	if DefaultVersion != expectedVersion {
		t.Fatalf("DefaultVersion = %q, want %q", DefaultVersion, expectedVersion)
	}
	if WendySDKRelease != expectedVersion+"-RELEASE" {
		t.Errorf("WendySDKRelease = %q, want %q", WendySDKRelease, expectedVersion+"-RELEASE")
	}

	expectedChecksums := map[string]string{
		"wasm":    "a61f0584c93283589f8b2f42db05c1f9a182b506c2957271402992655591dd7c",
		"x86_64":  "22a82805ead2c9cf1a955e47745ce38bfa849c6de6d8b920197082eea34e9810",
		"aarch64": "c8f53bb769ea72cd78b25ba152a96b9218a8512f752e9b2b99cab09ad95611cf",
	}
	if wasmSDKChecksum != expectedChecksums["wasm"] {
		t.Errorf("wasmSDKChecksum = %q, want %q", wasmSDKChecksum, expectedChecksums["wasm"])
	}
	for architecture, expected := range expectedChecksums {
		if architecture == "wasm" {
			continue
		}
		if actual := wendySDKChecksums[architecture]; actual != expected {
			t.Errorf("wendySDKChecksums[%q] = %q, want %q", architecture, actual, expected)
		}
	}
}

func TestEnsureSwiftVersion_AlreadyInstalled(t *testing.T) {
	original := execCommandContext
	t.Cleanup(func() { execCommandContext = original })

	var calls [][]string
	execCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		calls = append(calls, append([]string{name}, args...))
		return exec.CommandContext(ctx, "true")
	}

	if err := EnsureSwiftVersion(context.Background(), io.Discard, io.Discard); err != nil {
		t.Fatalf("EnsureSwiftVersion() unexpected error: %v", err)
	}

	if len(calls) != 1 {
		t.Fatalf("expected 1 call (which), got %d: %v", len(calls), calls)
	}
	if calls[0][0] != "swiftly" || calls[0][1] != "which" || calls[0][2] != DefaultVersion {
		t.Errorf("expected [swiftly which %s], got %v", DefaultVersion, calls[0])
	}
}

func TestEnsureSwiftVersion_InstallsWhenMissing(t *testing.T) {
	original := execCommandContext
	t.Cleanup(func() { execCommandContext = original })

	var calls [][]string
	execCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		call := append([]string{name}, args...)
		calls = append(calls, call)
		if len(args) > 0 && args[0] == "which" {
			return exec.CommandContext(ctx, "false")
		}
		return exec.CommandContext(ctx, "true")
	}

	if err := EnsureSwiftVersion(context.Background(), io.Discard, io.Discard); err != nil {
		t.Fatalf("EnsureSwiftVersion() unexpected error: %v", err)
	}

	if len(calls) != 2 {
		t.Fatalf("expected 2 calls (which + install), got %d: %v", len(calls), calls)
	}
	if calls[0][1] != "which" {
		t.Errorf("first call should be which, got %v", calls[0])
	}
	if calls[1][1] != "install" || calls[1][2] != DefaultVersion {
		t.Errorf("expected [swiftly install %s], got %v", DefaultVersion, calls[1])
	}
}

func TestEnsureSwiftVersion_NoManagerDoesNotBootstrap(t *testing.T) {
	orig := execCommandContext
	t.Cleanup(func() { execCommandContext = orig })
	var calls int
	execCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		calls++
		if name != "swiftly" || args[0] != "which" {
			t.Fatal("attempted to bootstrap a missing toolchain")
		}
		return exec.CommandContext(ctx, "nonexistent-binary-that-does-not-exist")
	}
	if err := EnsureSwiftVersion(t.Context(), nil, nil); err != ErrSwiftlyMissing || calls != 1 {
		t.Fatalf("calls %d, err %v", calls, err)
	}
}
func TestEnsureSwiftVersion_InstallFails(t *testing.T) {
	original := execCommandContext
	t.Cleanup(func() { execCommandContext = original })

	execCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "false")
	}

	err := EnsureSwiftVersion(context.Background(), io.Discard, io.Discard)
	if err == nil {
		t.Fatal("EnsureSwiftVersion() expected error on install failure, got nil")
	}
	if !strings.Contains(err.Error(), "installing Swift") {
		t.Errorf("expected install error message, got: %v", err)
	}
}

func TestEnsureSwiftVersion_Cancellation(t *testing.T) {
	original := execCommandContext
	t.Cleanup(func() { execCommandContext = original })

	execCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "true")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := EnsureSwiftVersion(ctx, io.Discard, io.Discard)
	if err == nil {
		t.Fatal("EnsureSwiftVersion() expected error on cancelled context, got nil")
	}
}

func TestActiveSwiftCommandUsesSwiftFromPath(t *testing.T) {
	original := execCommand
	t.Cleanup(func() { execCommand = original })

	var gotName string
	var gotArgs []string
	execCommand = func(name string, args ...string) *exec.Cmd {
		gotName = name
		gotArgs = append([]string(nil), args...)
		return exec.Command("true")
	}

	_ = ActiveSwiftCommand("package", "dump-package")

	if gotName != "swift" {
		t.Fatalf("expected swift command, got %q", gotName)
	}
	if fmt.Sprint(gotArgs) != "[package dump-package]" {
		t.Fatalf("unexpected args: %v", gotArgs)
	}
}

func TestFindSwiftSDK_AlreadyInstalled(t *testing.T) {
	original := execCommandContext
	t.Cleanup(func() { execCommandContext = original })

	installedSDK := fmt.Sprintf("%s-RELEASE_wendyos_aarch64", DefaultVersion)
	var calls [][]string

	execCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		calls = append(calls, append([]string{name}, args...))
		return exec.CommandContext(ctx, "echo", installedSDK)
	}

	got, err := FindSwiftSDK(context.Background(), "arm64", io.Discard, io.Discard)
	if err != nil {
		t.Fatalf("FindSwiftSDK() unexpected error: %v", err)
	}
	if got != installedSDK {
		t.Fatalf("expected SDK %q, got %q", installedSDK, got)
	}
	if len(calls) != 1 {
		t.Fatalf("expected 1 command (sdk list), got %d: %v", len(calls), calls)
	}
	if calls[0][0] != "swiftly" || calls[0][1] != "run" || calls[0][2] != "+"+DefaultVersion || calls[0][3] != "swift" || calls[0][4] != "sdk" || calls[0][5] != "list" {
		t.Fatalf("unexpected command: %v", calls[0])
	}
}

func TestFindSwiftSDKInstallsPinnedArtifactAndVerifiesAvailability(t *testing.T) {
	prev := execCommandContext
	t.Cleanup(func() { execCommandContext = prev })
	for _, tc := range []struct{ arch, sdk, checksum string }{
		{"amd64", DefaultVersion + "-RELEASE_wendyos_x86_64", wendySDKChecksums["x86_64"]},
		{"arm64", DefaultVersion + "-RELEASE_wendyos_aarch64", wendySDKChecksums["aarch64"]},
		{"wasm32", "swift-" + DefaultVersion + "-RELEASE_wasm", wasmSDKChecksum},
	} {
		t.Run(tc.arch, func(t *testing.T) {
			calls := 0
			execCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
				calls++
				if name != "swiftly" || len(args) < 5 || strings.Join(args[:4], " ") != "run +"+DefaultVersion+" swift sdk" {
					t.Fatalf("unexpected command %s %v", name, args)
				}
				switch calls {
				case 1, 3:
					if args[4] != "list" {
						t.Fatalf("expected sdk list, got %v", args)
					}
					if calls == 3 {
						return exec.CommandContext(ctx, "echo", tc.sdk)
					}
				case 2:
					if len(args) != 8 || args[4] != "install" || !strings.Contains(args[5], tc.sdk) || args[6] != "--checksum" || args[7] != tc.checksum {
						t.Fatalf("expected pinned artifact, got %v", args)
					}
				default:
					t.Fatalf("unexpected command %v", args)
				}
				return exec.CommandContext(ctx, "true")
			}
			got, err := FindSwiftSDK(t.Context(), tc.arch, nil, nil)
			if got != tc.sdk || err != nil || calls != 3 {
				t.Fatalf("got %q, err %v, calls %d", got, err, calls)
			}
		})
	}
}
