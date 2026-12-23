// Package swifttoolchain resolves pinned Swift tools, SDKs and executable
// products without a terminal. Callers choose whether to bootstrap swiftly
// itself and how to resolve ambiguous product names.
package swifttoolchain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/buildprocess"
)

const (
	DefaultVersion  = "6.3.2"
	WendySDKRelease = "6.3.2-RELEASE"
	wasmSDKChecksum = "a61f0584c93283589f8b2f42db05c1f9a182b506c2957271402992655591dd7c"
)

var wendySDKChecksums = map[string]string{
	"x86_64":  "22a82805ead2c9cf1a955e47745ce38bfa849c6de6d8b920197082eea34e9810",
	"aarch64": "c8f53bb769ea72cd78b25ba152a96b9218a8512f752e9b2b99cab09ad95611cf",
}

// ErrSwiftlyMissing means the toolchain manager itself is unavailable.
var ErrSwiftlyMissing = errors.New("swiftly is required but not installed")

var execCommandContext = exec.CommandContext
var execCommand = exec.Command

func flushWriter(writer io.Writer) {
	if flusher, ok := writer.(interface{ Flush() }); ok {
		flusher.Flush()
	}
}

// EnsureSwiftVersion installs the pinned version through an existing swiftly.
// It does not bootstrap the manager or prompt for permission.
func EnsureSwiftVersion(ctx context.Context, stdout, stderr io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	checkCmd := execCommandContext(ctx, "swiftly", "which", DefaultVersion)
	checkCmd.Stdout = io.Discard
	checkCmd.Stderr = io.Discard
	if err := buildprocess.Run(ctx, checkCmd); err == nil {
		return nil
	} else if errors.Is(err, exec.ErrNotFound) {
		return ErrSwiftlyMissing
	} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	// The manager is installed but the pinned version is unavailable.
	if err := ctx.Err(); err != nil {
		return err
	}

	cmd := execCommandContext(ctx, "swiftly", "install", DefaultVersion)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := buildprocess.Run(ctx, cmd)
	flushWriter(stdout)
	flushWriter(stderr)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return ErrSwiftlyMissing
		}
		return fmt.Errorf("installing Swift %s via swiftly: %w", DefaultVersion, err)
	}
	return nil
}

func SwiftCommandContext(ctx context.Context, args ...string) *exec.Cmd {
	return execCommandContext(ctx, "swiftly", append([]string{"run", "+" + DefaultVersion, "swift"}, args...)...)
}

func SwiftCommand(args ...string) *exec.Cmd {
	return execCommand("swiftly", append([]string{"run", "+" + DefaultVersion, "swift"}, args...)...)
}

func ActiveSwiftCommand(args ...string) *exec.Cmd {
	return execCommand("swift", args...)
}

// FindSwiftSDK finds or installs the pinned SDK using the caller's writers.
// A nil writer discards its output.
func FindSwiftSDK(ctx context.Context, architecture string, stdout, stderr io.Writer) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	sdkArch := architecture
	switch sdkArch {
	case "arm64":
		sdkArch = "aarch64"
	case "amd64":
		sdkArch = "x86_64"
	}

	isWasm := sdkArch == "wasm" || sdkArch == "wasm32"

	sdk, err := lookupSwiftSDK(ctx, sdkArch, isWasm)
	if err != nil {
		return "", err
	}
	if sdk != "" {
		return sdk, nil
	}

	if isWasm {
		if err := installWasmSwiftSDK(ctx, stdout, stderr); err != nil {
			return "", err
		}
	} else {
		if err := installWendySwiftSDK(ctx, sdkArch, stdout, stderr); err != nil {
			return "", err
		}
	}

	sdk, err = lookupSwiftSDK(ctx, sdkArch, isWasm)
	if err != nil {
		return "", err
	}
	if sdk == "" {
		return "", fmt.Errorf("Swift SDK installed but not found; run 'swift sdk list' to verify")
	}
	return sdk, nil
}

func lookupSwiftSDK(ctx context.Context, sdkArch string, isWasm bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	out, err := buildprocess.Output(ctx, SwiftCommandContext(ctx, "sdk", "list"))
	if err != nil {
		return "", fmt.Errorf("running 'swift sdk list': %w (is swiftly installed?)", err)
	}

	lines := strings.Split(strings.TrimSpace(string(out)), "\n")

	if isWasm {
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if strings.Contains(line, "wasm") && strings.Contains(line, DefaultVersion) {
				return line, nil
			}
		}
		return "", nil
	}

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.Contains(line, "wendyos") && strings.Contains(line, sdkArch) && strings.Contains(line, DefaultVersion) {
			return line, nil
		}
	}

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.Contains(line, sdkArch) && strings.Contains(line, "linux") && strings.Contains(line, DefaultVersion) {
			return line, nil
		}
	}

	return "", nil
}

func installWendySwiftSDK(ctx context.Context, sdkArch string, stdout, stderr io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	sdkName := fmt.Sprintf("%s-RELEASE_wendyos_%s", DefaultVersion, sdkArch)
	url := fmt.Sprintf(
		"https://github.com/wendylabsinc/wendy-swift-tools/releases/download/%s/%s.artifactbundle.zip",
		WendySDKRelease, sdkName,
	)

	fmt.Fprintf(stdout, "Installing WendyOS Swift SDK (%s)...\n", sdkName)

	checksum, ok := wendySDKChecksums[sdkArch]
	if !ok {
		return fmt.Errorf("no checksum available for architecture %s", sdkArch)
	}

	env, cleanup, err := unzipOverwriteEnv()
	if err != nil {
		return fmt.Errorf("setting up unzip wrapper: %w", err)
	}
	defer cleanup()

	cmd := SwiftCommandContext(ctx, "sdk", "install", url, "--checksum", checksum)
	cmd.Env = env
	cmd.Stdout = stdout
	var stderrBuf bytes.Buffer
	cmd.Stderr = io.MultiWriter(stderr, &stderrBuf)

	if err := buildprocess.Run(ctx, cmd); err != nil {
		flushWriter(stdout)
		flushWriter(stderr)
		if out := strings.TrimSpace(stderrBuf.String()); out != "" {
			return fmt.Errorf("installing Swift SDK from %s: %w\n%s", url, err, out)
		}
		return fmt.Errorf("installing Swift SDK from %s: %w", url, err)
	}

	flushWriter(stdout)
	flushWriter(stderr)
	fmt.Fprintln(stdout, "Swift SDK installed.")
	flushWriter(stdout)
	return nil
}

func installWasmSwiftSDK(ctx context.Context, stdout, stderr io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	sdkName := fmt.Sprintf("swift-%s-RELEASE", DefaultVersion)
	url := fmt.Sprintf(
		"https://download.swift.org/swift-%s-release/wasm-sdk/%s/%s_wasm.artifactbundle.tar.gz",
		DefaultVersion, sdkName, sdkName,
	)

	fmt.Fprintf(stdout, "Installing Swift WASM SDK (%s)...\n", sdkName)

	env, cleanup, err := unzipOverwriteEnv()
	if err != nil {
		return fmt.Errorf("setting up unzip wrapper: %w", err)
	}
	defer cleanup()

	cmd := SwiftCommandContext(ctx, "sdk", "install", url, "--checksum", wasmSDKChecksum)
	cmd.Env = env
	cmd.Stdout = stdout
	var stderrBuf bytes.Buffer
	cmd.Stderr = io.MultiWriter(stderr, &stderrBuf)

	if err := buildprocess.Run(ctx, cmd); err != nil {
		flushWriter(stdout)
		flushWriter(stderr)
		if out := strings.TrimSpace(stderrBuf.String()); out != "" {
			return fmt.Errorf("installing Swift WASM SDK from %s: %w\n%s", url, err, out)
		}
		return fmt.Errorf("installing Swift WASM SDK from %s: %w", url, err)
	}

	fmt.Fprintln(stdout, "Swift SDK installed.")
	flushWriter(stdout)
	return nil
}

// AmbiguousProductError lists the available executable products in manifest order.
type AmbiguousProductError struct{ Candidates []string }

func (e *AmbiguousProductError) Error() string {
	return fmt.Sprintf("Package.swift has multiple executable products (%s)", strings.Join(e.Candidates, ", "))
}

// FindProduct prefers override, then executable products, then executable
// targets. activeSwift selects swift on PATH instead of the pinned toolchain.
func FindProduct(ctx context.Context, dir, override string, activeSwift bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if override != "" {
		return override, nil
	}
	var stderr bytes.Buffer
	var cmd *exec.Cmd
	if activeSwift {
		cmd = execCommandContext(ctx, "swift", "package", "dump-package")
	} else {
		cmd = SwiftCommandContext(ctx, "package", "dump-package")
	}
	cmd.Dir = dir
	cmd.Stderr = &stderr
	out, err := buildprocess.Output(ctx, cmd)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = strings.TrimSpace(string(out))
		}
		return "", fmt.Errorf("swift package dump-package failed: %s: %w", errMsg, err)
	}

	var manifest struct {
		Products []struct {
			Name string                     `json:"name"`
			Type map[string]json.RawMessage `json:"type"`
		} `json:"products"`
		Targets []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"targets"`
	}
	if err := json.Unmarshal(out, &manifest); err != nil {
		return "", fmt.Errorf("could not parse Package.swift manifest: %w", err)
	}

	var candidates []string
	for _, product := range manifest.Products {
		if _, ok := product.Type["executable"]; ok {
			candidates = append(candidates, product.Name)
		}
	}

	if len(candidates) == 0 {
		for _, target := range manifest.Targets {
			if target.Type == "executable" {
				candidates = append(candidates, target.Name)
			}
		}
	}

	if len(candidates) == 0 {
		return "", fmt.Errorf("Package.swift has no executable products or targets")
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}

	return "", &AmbiguousProductError{Candidates: candidates}
}
