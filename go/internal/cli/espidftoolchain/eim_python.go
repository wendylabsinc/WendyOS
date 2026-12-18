package espidftoolchain

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/version"
)

const minEIMPythonVersion = "3.13.0"

var (
	stableVersion    = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:\+[0-9A-Za-z.-]+)?$`)
	pythonExecutable = regexp.MustCompile(`^python(?:[0-9]+(?:\.[0-9]+)?)?$`)
)

type eimPythonPolicy struct {
	upperExclusive string
}

func pythonPolicyForEIM(eimVersion string) eimPythonPolicy {
	switch {
	case version.CompareVersions(eimVersion, "0.22.0") < 0:
		return eimPythonPolicy{upperExclusive: "3.15.0"}
	case version.CompareVersions(eimVersion, "0.23.4") <= 0:
		return eimPythonPolicy{upperExclusive: "3.16.0"}
	default:
		return eimPythonPolicy{}
	}
}

func (p eimPythonPolicy) supports(v string) bool {
	if !stableVersion.MatchString(v) {
		return false
	}
	base := strings.SplitN(v, "+", 2)[0]
	return version.CompareVersions(base, minEIMPythonVersion) >= 0 &&
		(p.upperExclusive == "" || version.CompareVersions(base, p.upperExclusive) < 0)
}

func (p eimPythonPolicy) requirement() string {
	if p.upperExclusive == "" {
		return "stable Python " + minEIMPythonVersion + " or newer"
	}
	return "stable Python " + minEIMPythonVersion + " or newer and below " + p.upperExclusive
}

func eimPythonDirs() []string {
	dirs := filepath.SplitList(os.Getenv("PATH"))
	var patterns []string
	switch runtime.GOOS {
	case "darwin":
		patterns = []string{
			"/opt/homebrew/opt/python@*/bin",
			"/usr/local/opt/python@*/bin",
			"/Library/Frameworks/Python.framework/Versions/*/bin",
		}
		dirs = append(dirs, "/opt/local/bin")
	case "windows":
		patterns = []string{
			filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "Python", "Python*"),
			filepath.Join(os.Getenv("ProgramFiles"), "Python*"),
		}
	}
	for _, pattern := range patterns {
		matches, _ := filepath.Glob(pattern)
		dirs = append(dirs, matches...)
	}
	return dirs
}

func chooseEIMPython(ctx context.Context, eimVersion string) (path, detectedVersion string, err error) {
	if runtime.GOOS == "darwin" && eimVersion == "0.20.0" {
		// This release checks these paths before PATH, even in the CLI.
		// https://github.com/espressif/idf-im-ui/blob/v0.20.0/src-tauri/src/lib/python_utils.rs#L1237-L1250
		path, detectedVersion, err = eimPythonBeforePATH(ctx, []string{
			"/opt/homebrew/bin/python3", "/usr/local/bin/python3", "/opt/local/bin/python3", "/usr/bin/python3",
		})
		if path != "" || err != nil {
			return path, detectedVersion, err
		}
	}
	policy := pythonPolicyForEIM(eimVersion)
	seen := make(map[string]bool)
	var rejected []string
	for _, dir := range eimPythonDirs() {
		if !filepath.IsAbs(dir) || seen[dir] {
			continue
		}
		seen[dir] = true
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			name := entry.Name()
			if runtime.GOOS == "windows" {
				if !strings.HasSuffix(strings.ToLower(name), ".exe") {
					continue
				}
				name = name[:len(name)-len(".exe")]
			}
			if !pythonExecutable.MatchString(name) {
				continue
			}
			candidate := filepath.Join(dir, entry.Name())
			info, statErr := os.Stat(candidate)
			if statErr != nil || !info.Mode().IsRegular() {
				continue
			}
			detected, runErr := probeEIMPythonVersion(ctx, candidate)
			if ctx.Err() != nil {
				return "", "", ctx.Err()
			}
			if runErr != nil || !policy.supports(detected) {
				if detected != "" {
					rejected = append(rejected, fmt.Sprintf("%s (%s)", candidate, detected))
				}
				continue
			}
			if strings.HasPrefix(detected, "3.13.") {
				return candidate, detected, nil
			}
			if path == "" {
				path, detectedVersion = candidate, detected
			}
		}
	}
	if path != "" {
		return path, detectedVersion, nil
	}
	if len(rejected) > 0 {
		return "", "", fmt.Errorf("EIM %s requires %s. Found %s", eimVersion, policy.requirement(), strings.Join(rejected, ", "))
	}
	return "", "", fmt.Errorf("EIM %s requires %s. No usable Python interpreter was found on PATH or in standard installation locations", eimVersion, policy.requirement())
}

func probeEIMPythonVersion(ctx context.Context, python string) (string, error) {
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	output, err := execCommandContext(probe, python, "--version").CombinedOutput()
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(output)), "Python ")), err
}

func eimPythonBeforePATH(ctx context.Context, candidates []string) (string, string, error) {
	policy := pythonPolicyForEIM("0.20.0")
	for _, candidate := range candidates {
		detected, err := probeEIMPythonVersion(ctx, candidate)
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		if err != nil || !strings.HasPrefix(detected, "3.") {
			continue
		}
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		err = execCommandContext(probe, candidate, "-c", "import sys; sys.exit(0)").Run()
		cancel()
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		if err != nil {
			continue
		}
		if !policy.supports(detected) {
			return "", "", fmt.Errorf("EIM 0.20.0 selects Python %s at %s before looking on PATH. %s is required. Upgrade EIM to use a different interpreter on PATH", detected, candidate, policy.requirement())
		}
		return candidate, detected, nil
	}
	return "", "", nil
}

// pythonLauncher makes EIM use the chosen interpreter: bin, first on PATH,
// holds a python3, the first name EIM looks for.
type pythonLauncher struct {
	// dir is a temporary directory holding bin. EIM runs in it, and its name
	// names the ESP-IDF venv.
	dir string
	bin string
	// base is the interpreter that a venv made by the launcher is based on.
	base string
}

func makePythonLauncher(ctx context.Context, python string) (pythonLauncher, error) {
	dir, err := os.MkdirTemp("", "wendy-eim-python-")
	if err != nil {
		return pythonLauncher{}, err
	}
	launcher := pythonLauncher{dir: dir, bin: dir, base: python}
	if runtime.GOOS == "windows" {
		err = makeWindowsPythonLauncher(ctx, &launcher, python)
	} else {
		err = os.WriteFile(filepath.Join(dir, "python3"), []byte("#!/bin/sh\nexec "+shellQuote(python)+" \"$@\"\n"), 0700)
	}
	if err != nil {
		os.RemoveAll(dir)
		return pythonLauncher{}, err
	}
	return launcher, nil
}

// makeWindowsPythonLauncher makes the launcher a venv of python, whose
// python.exe starts python. A batch file cannot stand in for it: EIM passes
// multi-line scripts with -c, and Rust refuses to pass a line break to a batch
// file ("batch file arguments are invalid"). The venv sees the packages of
// python, so EIM finds its pip, and a venv made from the launcher is based on
// python, as a venv made from python is.
func makeWindowsPythonLauncher(ctx context.Context, launcher *pythonLauncher, python string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if output, err := execCommandContext(ctx, python, "-m", "venv", "--without-pip", "--system-site-packages", launcher.dir).CombinedOutput(); err != nil {
		return eimCommandError("creating a Python launcher for EIM with "+python, output, err)
	}
	launcher.bin = filepath.Join(launcher.dir, "Scripts")
	// The redirector starts the python.exe of the base installation whatever
	// its own name.
	python3 := filepath.Join(launcher.bin, "python3.exe")
	if err := copyFile(filepath.Join(launcher.bin, "python.exe"), python3); err != nil {
		return fmt.Errorf("creating a Python launcher for EIM: %w", err)
	}
	// An installation manager such as the Python install manager can put a
	// stub on PATH that starts the real interpreter, which the ESP-IDF venv
	// then reports as its base.
	output, err := execCommandContext(ctx, python3, "-c", "import os, sys; print(os.path.realpath(sys._base_executable))").CombinedOutput()
	base := strings.TrimSpace(string(output))
	if err == nil && !filepath.IsAbs(base) {
		err = errors.New("unexpected output")
	}
	if err != nil {
		return eimCommandError("checking the Python launcher for EIM", output, err)
	}
	launcher.base = base
	return nil
}

func copyFile(from, to string) error {
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	if err != nil {
		return err
	}
	if _, err := io.Copy(target, source); err != nil {
		target.Close()
		return err
	}
	return target.Close()
}
