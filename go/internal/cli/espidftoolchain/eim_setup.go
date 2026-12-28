package espidftoolchain

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// EIMToolchain identifies the ESP-IDF installation and the chip it must build.
type EIMToolchain struct {
	Version string
	Target  string
	Preview bool
}

// BrokenEIMToolchainError identifies an existing installation that failed validation.
type BrokenEIMToolchainError struct {
	Toolchain EIMToolchain
	Path      string
	cause     error
}

func (e *BrokenEIMToolchainError) Error() string {
	return fmt.Sprintf("ESP-IDF %s at %s failed verification: %v", e.Toolchain.Version, e.Path, e.cause)
}

func (e *BrokenEIMToolchainError) Unwrap() error { return e.cause }

type eimInstallation struct {
	path       string
	status     string
	sharedWith string
}

// Older EIM releases omit the status. The remaining brackets delimit the
// checkout path, which can itself contain spaces and brackets.
var eimListEntry = regexp.MustCompile(`^-\s+(.+?)\s+\[(?:(?i:(ok|finished|in progress|failed|being repaired|broken))\]\s+\[)?(.*)\]$`)

func parseEIMInstallation(output, version string) (eimInstallation, error) {
	var installation eimInstallation
	otherPaths := make(map[string]string)
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		entry := eimListEntry.FindStringSubmatch(line)
		if entry == nil {
			if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "-" && fields[1] == version {
				return eimInstallation{}, fmt.Errorf("cannot read ESP-IDF %s in eim list: %s", version, line)
			}
			continue
		}
		name := strings.TrimSuffix(entry[1], " (selected)")
		state, path := entry[2], entry[3]
		if name != version {
			if filepath.IsAbs(path) {
				otherPaths[filepath.Clean(path)] = name
			}
			continue
		}
		if installation.path != "" || !filepath.IsAbs(path) {
			return eimInstallation{}, fmt.Errorf("cannot uniquely identify the checkout for ESP-IDF %s in eim list: %s", version, line)
		}
		installation = eimInstallation{path: filepath.Clean(path), status: strings.ToLower(strings.TrimSpace(state))}
	}
	if installation.path != "" {
		for path, name := range otherPaths {
			if path == installation.path || strings.HasPrefix(path, installation.path+string(filepath.Separator)) || sameFile(path, installation.path) {
				installation.sharedWith = name
				break
			}
		}
	}
	return installation, nil
}

func findEIMInstallation(ctx context.Context, version string) (eimInstallation, error) {
	output, err := execCommandContext(ctx, "eim", "--locale", "en", "list").CombinedOutput()
	if err != nil {
		return eimInstallation{}, eimCommandError("running eim list", output, err)
	}
	return parseEIMInstallation(string(output), version)
}

// EnsureEIMToolchain validates an existing install, or provisions and smoke
// tests a missing one. Only the caller can authorize removing an installation.
func EnsureEIMToolchain(ctx context.Context, toolchain EIMToolchain, out io.Writer) error {
	eimVersion, err := checkEIMVersion(ctx)
	if err != nil {
		return err
	}
	toolsDir, lock, err := lockEIMTools(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	installation, err := findEIMInstallation(ctx, toolchain.Version)
	if err != nil {
		return err
	}
	if installation.path == "" {
		return provisionEIMToolchain(ctx, toolchain, eimVersion, toolsDir, nil, out)
	}
	return verifyRegisteredEIMToolchain(ctx, toolchain, eimVersion, installation, "", toolsDir, out)
}

// ReinstallEIMToolchain replaces the installation identified by a verification
// failure. The caller must obtain confirmation before calling it.
func ReinstallEIMToolchain(ctx context.Context, broken *BrokenEIMToolchainError, out io.Writer) error {
	eimVersion, err := checkEIMVersion(ctx)
	if err != nil {
		return err
	}
	toolsDir, lock, err := lockEIMTools(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	return provisionEIMToolchain(ctx, broken.Toolchain, eimVersion, toolsDir, broken, out)
}

func lockEIMTools(ctx context.Context) (string, *flock.Flock, error) {
	configDir, err := config.ConfigDir()
	if err != nil {
		return "", nil, err
	}
	toolsDir := filepath.Join(configDir, "esp-idf-tools")
	if err := os.MkdirAll(toolsDir, 0700); err != nil {
		return "", nil, fmt.Errorf("creating EIM tools directory: %w", err)
	}
	lock := flock.New(filepath.Join(toolsDir, ".wendy-install.lock"))
	if _, err := lock.TryLockContext(ctx, 200*time.Millisecond); err != nil {
		return "", nil, fmt.Errorf("locking EIM toolchain: %w", err)
	}
	return toolsDir, lock, nil
}

// CommandOutput renders the stages of a build and runs its commands, whose
// output it receives. Text written to it is part of that output.
type CommandOutput interface {
	io.Writer
	StartStep(heading string)
	Run(context.Context, *exec.Cmd) error
	// ClearProgress makes room for output that does not go through it.
	ClearProgress()
}

// The caller holds the EIM tools lock throughout provisioning and verification.
func provisionEIMToolchain(ctx context.Context, toolchain EIMToolchain, eimVersion, toolsDir string, broken *BrokenEIMToolchainError, out io.Writer) error {
	progress, _ := out.(CommandOutput)
	if progress != nil {
		progress.StartStep("Installing ESP-IDF toolchain...")
	}
	python, version, err := chooseEIMPython(ctx, eimVersion)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Using Python %s (%s) for ESP-IDF %s.\n", version, python, toolchain.Version)

	help, err := execCommandContext(ctx, "eim", "install", "--help").CombinedOutput()
	if err != nil {
		return eimCommandError("checking eim install options", help, err)
	}
	args := []string{"install", "-i", toolchain.Version, "-n", "true", "-a", "false"}
	if strings.Contains(string(help), "--idf-tools") {
		args = append(args, "--idf-tools", "cmake,ninja")
	} else if err := checkEIMHostCMake(ctx); err != nil {
		return err
	}

	launcher, err := makePythonLauncher(ctx, python)
	if err != nil {
		return err
	}
	defer os.RemoveAll(launcher.dir)
	// Share downloaded tools across Wendy installs. A separate tools root
	// keeps EIM from preferring a previously bundled Python over PATH.
	// A fresh venv directory is required because eim remove keeps old venvs.
	args = append(args, "--tool-install-folder-name", toolsDir, "--python-env-folder-name", filepath.Base(launcher.dir))
	// Recheck even for a fresh install. EIM can create an InProgress record
	// before installing, so never overwrite a registration made while probing.
	current, err := findEIMInstallation(ctx, toolchain.Version)
	if err != nil {
		return err
	}
	if broken != nil {
		if current.path != broken.Path {
			return fmt.Errorf("ESP-IDF %s installation changed while preparing recovery (expected %s, found %q)", toolchain.Version, broken.Path, current.path)
		}
		if current.sharedWith != "" {
			return fmt.Errorf("ESP-IDF %s at %s shares its checkout with %s. Recovery requires separate checkouts", toolchain.Version, current.path, current.sharedWith)
		}
		err := verifyRegisteredEIMToolchain(ctx, toolchain, eimVersion, current, "", toolsDir, out)
		var stillBroken *BrokenEIMToolchainError
		if !errors.As(err, &stillBroken) {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// EIM remove accepts the unique name, not the checkout path.
		removed, err := execCommandContext(ctx, "eim", "remove", toolchain.Version).CombinedOutput()
		if err != nil {
			return eimCommandError("removing ESP-IDF "+toolchain.Version, removed, err)
		}
		current, err = findEIMInstallation(ctx, toolchain.Version)
		if err != nil {
			return err
		}
	}
	if current.path != "" {
		return fmt.Errorf("ESP-IDF %s is still registered at %s", toolchain.Version, current.path)
	}

	fmt.Fprintf(out, "Installing ESP-IDF %s (this may take a while)...\n", toolchain.Version)
	cmd := execCommandContext(ctx, "eim", args...)
	cmd.Dir = launcher.dir
	cmd.Env = append(cmd.Environ(), "PATH="+launcher.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	run := cmd.Run
	if progress != nil {
		run = func() error { return progress.Run(ctx, cmd) }
	} else {
		cmd.Stdout, cmd.Stderr = out, os.Stderr
	}
	if err := run(); err != nil {
		return fmt.Errorf("installing ESP-IDF %s via eim: %w", toolchain.Version, err)
	}
	if err := os.RemoveAll(launcher.dir); err != nil {
		return fmt.Errorf("removing the temporary Python launcher: %w", err)
	}
	installation, err := findEIMInstallation(ctx, toolchain.Version)
	if err != nil {
		return err
	}
	if installation.path == "" {
		return fmt.Errorf("eim did not register ESP-IDF %s after installation", toolchain.Version)
	}
	marker := eimSmokeMarker(toolsDir, toolchain, installation.path)
	file, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		err = file.Close()
	} else if errors.Is(err, os.ErrExist) {
		err = nil
	}
	if err != nil {
		return fmt.Errorf("recording pending ESP-IDF smoke verification: %w", err)
	}
	return verifyRegisteredEIMToolchain(ctx, toolchain, eimVersion, installation, launcher.base, toolsDir, out)
}

func eimSmokeMarker(toolsDir string, toolchain EIMToolchain, checkout string) string {
	key := fmt.Sprintf("%q %q %q %t", toolchain.Version, filepath.Clean(checkout), toolchain.Target, toolchain.Preview)
	return filepath.Join(toolsDir, fmt.Sprintf(".wendy-smoke-pending-%x", sha256.Sum256([]byte(key))))
}

func verifyRegisteredEIMToolchain(ctx context.Context, toolchain EIMToolchain, eimVersion string, installation eimInstallation, expectedPython, toolsDir string, out io.Writer) error {
	marker := eimSmokeMarker(toolsDir, toolchain, installation.path)
	info, err := os.Lstat(marker)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("checking pending ESP-IDF smoke verification: %w", err)
	}
	if info != nil && !info.Mode().IsRegular() {
		return fmt.Errorf("ESP-IDF smoke verification marker is not a regular file: %s", marker)
	}
	if err := verifyEIMToolchain(ctx, toolchain, eimVersion, installation, expectedPython); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &BrokenEIMToolchainError{Toolchain: toolchain, Path: installation.path, cause: err}
	}
	if info == nil {
		return nil
	}
	fmt.Fprintf(out, "Testing ESP-IDF %s with hello_world for %s...\n", toolchain.Version, toolchain.Target)
	progress, _ := out.(CommandOutput)
	if err := smokeTestEIMToolchain(ctx, toolchain, installation.path, progress); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return err
		}
		return &BrokenEIMToolchainError{Toolchain: toolchain, Path: installation.path, cause: err}
	}
	if err := os.Remove(marker); err != nil {
		return fmt.Errorf("clearing pending ESP-IDF smoke verification: %w", err)
	}
	fmt.Fprintln(out, "ESP-IDF hello_world smoke build passed.")
	return nil
}

func checkEIMHostCMake(ctx context.Context) error {
	output, err := execCommandContext(ctx, "cmake", "--version").CombinedOutput()
	if err == nil {
		err = checkCMakeVersion(string(output))
	}
	if err != nil {
		return eimCommandError("this EIM release requires host CMake 3.22 or newer", output, err)
	}
	return nil
}

func checkCMakeVersion(output string) error {
	match := cmakeVersionLine.FindStringSubmatch(output)
	if len(match) != 3 {
		return errors.New("could not read CMake version")
	}
	major, _ := strconv.Atoi(match[1])
	minor, _ := strconv.Atoi(match[2])
	if major < 3 || major == 3 && minor < 22 {
		return errors.New("CMake 3.22 or newer is required")
	}
	return nil
}

var (
	cmakeVersionLine = regexp.MustCompile(`(?m)^cmake version ([0-9]+)\.([0-9]+)\.`)
	idfVersionLine   = regexp.MustCompile(`(?m)^ESP-IDF (v\S+)`)
)

func verifyEIMToolchain(ctx context.Context, toolchain EIMToolchain, eimVersion string, installation eimInstallation, expectedPython string) error {
	switch installation.status {
	case "", "ok", "finished":
	default:
		return fmt.Errorf("eim reports status %q", installation.status)
	}
	if info, err := os.Stat(filepath.Join(installation.path, "tools", "idf.py")); err != nil || !info.Mode().IsRegular() {
		return errors.New("ESP-IDF checkout is missing tools/idf.py")
	}
	python, err := probeEIMEnvironment(ctx, toolchain.Version)
	if err != nil {
		return err
	}
	idfCommand := `"$IDF_PYTHON_ENV_PATH/bin/python" "$IDF_PATH/tools/idf.py" --version`
	if runtime.GOOS == "windows" {
		idfCommand = `& "$env:IDF_PYTHON_ENV_PATH/Scripts/python.exe" "$env:IDF_PATH/tools/idf.py" --version`
	}
	if policy := pythonPolicyForEIM(eimVersion); !policy.supports(python.version) {
		return fmt.Errorf("ESP-IDF uses unsupported Python %s at %s. EIM %s requires %s", python.version, python.path, eimVersion, policy.requirement())
	}
	if !sameFile(python.checkout, installation.path) {
		return fmt.Errorf("EIM activated ESP-IDF at %s instead of %s", python.checkout, installation.path)
	}
	if expectedPython != "" && !sameFile(python.base, expectedPython) {
		return fmt.Errorf("ESP-IDF uses base Python %s, expected %s", python.base, expectedPython)
	}

	compiler := "riscv32-esp-elf-gcc"
	switch toolchain.Target {
	case "esp32", "esp32s2", "esp32s3":
		compiler = "xtensa-esp-elf-gcc"
	}
	for _, check := range []struct{ name, command string }{
		{"idf.py", idfCommand},
		{"cmake", "cmake --version"},
		{"ninja", "ninja --version"},
		{compiler, compiler + " --version"},
	} {
		output, err := eimRunCheck(ctx, check.command, toolchain.Version)
		if err == nil && check.name == "cmake" {
			err = checkCMakeVersion(string(output))
		}
		if err == nil && check.name == "idf.py" {
			match := idfVersionLine.FindStringSubmatch(string(output))
			if match == nil || !SameIDFVersion(match[1], toolchain.Version) {
				err = fmt.Errorf("expected ESP-IDF %s", toolchain.Version)
			}
		}
		if err != nil {
			return eimCommandError("checking "+check.name+" in the ESP-IDF environment", output, err)
		}
	}
	return nil
}

// eimRunTimeout bounds one check run with 'eim run'. On Windows, eim
// activates ESP-IDF in PowerShell and then synchronizes the components, which
// alone can take half a minute.
const eimRunTimeout = 2 * time.Minute

func eimRunCheck(ctx context.Context, command, version string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, eimRunTimeout)
	defer cancel()
	return execCommandContext(ctx, "eim", "run", command, version).CombinedOutput()
}

// EIMPythonPath returns the interpreter path that idf.py records in CMakeCache.txt.
func EIMPythonPath(ctx context.Context, version string) (string, error) {
	env, err := probeEIMEnvironment(ctx, version)
	return env.path, err
}

type eimEnvironment struct {
	path, version, base, checkout string
}

func probeEIMEnvironment(ctx context.Context, version string) (eimEnvironment, error) {
	// Run the interpreter selected by IDF, independent of any python aliases.
	const pythonProbe = `import os, sys; print("WENDY_PYTHON"); print(sys.executable); print(sys.version.split()[0]); print(os.path.realpath(sys._base_executable)); print(os.path.realpath(os.environ["IDF_PATH"]))`
	pythonCommand := `"$IDF_PYTHON_ENV_PATH/bin/python" -c ` + shellQuote(pythonProbe)
	if runtime.GOOS == "windows" {
		pythonCommand = `& "$env:IDF_PYTHON_ENV_PATH/Scripts/python.exe" -c '` + pythonProbe + `'`
	}
	output, err := eimRunCheck(ctx, pythonCommand, version)
	if err != nil {
		return eimEnvironment{}, eimCommandError("activating ESP-IDF and checking its Python", output, err)
	}
	_, probe, ok := strings.Cut(strings.ReplaceAll(string(output), "\r\n", "\n"), "WENDY_PYTHON\n")
	lines := strings.Split(probe, "\n")
	if !ok || len(lines) < 4 || !filepath.IsAbs(lines[0]) {
		return eimEnvironment{}, fmt.Errorf("ESP-IDF Python probe returned unexpected output: %s", strings.TrimSpace(string(output)))
	}
	return eimEnvironment{path: lines[0], version: lines[1], base: lines[2], checkout: lines[3]}, nil
}

func sameFile(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
}

func smokeTestEIMToolchain(ctx context.Context, toolchain EIMToolchain, checkout string, progress CommandOutput) error {
	dir, err := os.MkdirTemp("", "wendy-idf-hello-world-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	example := filepath.Join(checkout, "examples", "get-started", "hello_world")
	if err := os.CopyFS(dir, os.DirFS(example)); err != nil {
		return fmt.Errorf("copying the ESP-IDF hello_world example: %w", err)
	}
	args := []string{"-DIDF_TARGET=" + toolchain.Target, "build"}
	if toolchain.Preview {
		args = append([]string{"--preview"}, args...)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := EIMCommandContext(ctx, toolchain.Version, "idf.py", args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "IDF_COMPONENT_MANAGER=0", "IDF_TARGET="+toolchain.Target)
	operation := "building ESP-IDF hello_world for " + toolchain.Target
	var output []byte
	if progress != nil {
		err = progress.Run(ctx, cmd)
	} else {
		output, err = cmd.CombinedOutput()
	}
	if ctx.Err() != nil {
		return fmt.Errorf("%s: %w", operation, ctx.Err())
	}
	if err != nil {
		return eimCommandError(operation, output, err)
	}
	return nil
}

func eimCommandError(operation string, output []byte, err error) error {
	details := strings.TrimSpace(string(output))
	if len(details) > 8192 {
		details = "…\n" + details[len(details)-8192:]
	}
	if details == "" {
		return fmt.Errorf("%s: %w", operation, err)
	}
	return fmt.Errorf("%s: %w\n%s", operation, err, details)
}
