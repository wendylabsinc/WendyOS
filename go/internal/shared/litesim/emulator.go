package litesim

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// Pin both the source commit and the installer contents. Update these together
// after reviewing the installer when changing the emulator release.
const espEmulatorInstallerURL = "https://raw.githubusercontent.com/espressif/esp-emulator/0933dd1fe1398f4e0094fb53481699e4b9e10f31/install.sh"
const espEmulatorInstallerSHA256 = "7d116867e9a54b8ab90b12fffec93eb5782b3b01f74191078be5278fa6fd5688"
const espEmulatorVersion = "0.48.0"

// Emulator locates the ESP emulator. The zero value only looks for an
// installed binary. Hosts that offer installation supply ApproveInstall.
type Emulator struct {
	ApproveInstall func() error
	LookPath       func(string) (string, error)
	Dir            func() (string, error)
	Install        func(context.Context, string) error
}

// EnsureESPEmulator finds an existing binary without prompting or installing.
func EnsureESPEmulator(ctx context.Context) (string, error) {
	return (Emulator{}).Ensure(ctx, runtime.GOOS, runtime.GOARCH)
}

// Ensure checks PATH and the managed installation before requesting consent.
func (e Emulator) Ensure(ctx context.Context, hostOS, arch string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if e.LookPath == nil {
		e.LookPath = exec.LookPath
	}
	if e.Install == nil {
		e.Install = InstallESPEmulator
	}
	if e.Dir == nil {
		e.Dir = func() (string, error) {
			dir, err := config.ConfigDir()
			return filepath.Join(dir, "tools", "esp-emulator"), err
		}
	}
	if path, err := e.LookPath("esp-emu"); err == nil {
		return path, nil
	}
	dir, err := e.Dir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "esp-emu")
	if resolved, err := e.LookPath(path); err == nil {
		return resolved, nil
	}
	if !((hostOS == "darwin" && arch == "arm64") || (hostOS == "linux" && (arch == "amd64" || arch == "arm64"))) {
		if hostOS == "windows" {
			return "", fmt.Errorf("ESP32 Emulator has no native Windows release; install Wendy in WSL2 (Ubuntu x86_64 or ARM64), then start the simulator there to install the emulator")
		}
		return "", fmt.Errorf("ESP32 Emulator has no prebuilt release for %s/%s; use Apple Silicon macOS or x86_64/ARM64 Linux (https://github.com/espressif/esp-emulator)", hostOS, arch)
	}
	if e.ApproveInstall == nil {
		return "", fmt.Errorf("ESP32 Emulator is required; install esp-emu before starting a Wendy Lite simulator")
	}
	if err := e.ApproveInstall(); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := e.Install(ctx, dir); err != nil {
		return "", fmt.Errorf("installing ESP32 Emulator: %w", err)
	}
	resolved, err := e.LookPath(path)
	if err != nil {
		return "", fmt.Errorf("ESP32 Emulator installer finished but %s is not executable: %w", path, err)
	}
	return resolved, nil
}

// InstallESPEmulator uses Espressif's platform-aware installer, installing for this user only.
// The absolute binary path lets the current command continue without a shell
// restart or a process-wide PATH change.
func InstallESPEmulator(ctx context.Context, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	for _, binary := range []string{"sh", "curl", "tar"} {
		if _, err := exec.LookPath(binary); err != nil {
			return fmt.Errorf("install %s first: %w", binary, err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, espEmulatorInstallerURL, nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading Espressif installer: HTTP %d", resp.StatusCode)
	}
	script, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil {
		return err
	}
	if len(script) > 1<<20 {
		return fmt.Errorf("Espressif installer exceeds 1 MiB")
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(script)); got != espEmulatorInstallerSHA256 {
		return fmt.Errorf("Espressif installer SHA-256 mismatch: expected %s, got %s", espEmulatorInstallerSHA256, got)
	}
	f, err := os.CreateTemp("", "wendy-esp-install-*.sh")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(script); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Installing ESP32 Emulator from Espressif...")
	cmd := exec.CommandContext(ctx, "sh", f.Name(), "--version", espEmulatorVersion, "--bin-dir", dir)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	return cmd.Run()
}
