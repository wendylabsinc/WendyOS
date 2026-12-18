package espidftoolchain

import (
	"context"
	"fmt"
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

func makePythonLauncher(python string) (string, error) {
	dir, err := os.MkdirTemp("", "wendy-eim-python-")
	if err != nil {
		return "", err
	}
	name, script := "python3", "#!/bin/sh\nexec "+shellQuote(python)+" \"$@\"\n"
	if runtime.GOOS == "windows" {
		name = "python3.cmd"
		script = "@echo off\r\n\"" + strings.ReplaceAll(python, "%", "%%") + "\" %*\r\n"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}
