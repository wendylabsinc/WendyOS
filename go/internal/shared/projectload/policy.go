package projectload

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
)

// WorkingDir resolves an optional prefix without changing process-wide state.
func WorkingDir(prefix string) (string, error) {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return os.Getwd()
	}

	abs, err := filepath.Abs(prefix)
	if err != nil {
		return "", fmt.Errorf("resolving %q: %w", prefix, err)
	}

	info, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%q does not exist", prefix)
		}
		return "", fmt.Errorf("checking %q: %w", prefix, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q is not a directory", prefix)
	}

	return abs, nil
}

// DefaultBuildHost resolves the saved build host without contacting it.
func DefaultBuildHost() (string, error) {
	cfg, err := config.Load()
	if err != nil {
		return "", fmt.Errorf("loading config: %w", err)
	}
	return strings.TrimSpace(cfg.DefaultBuildHost), nil
}

// CheckBuildHost rejects remote builds for unsupported project or target types.
func CheckBuildHost(host, project string) error {
	if strings.TrimSpace(host) == "" {
		return nil
	}
	return fmt.Errorf("build host %s cannot build %s; remote builds support Dockerfile/Stagefile container image projects only (remove --build-host or clear defaultBuildHost to build locally)", host, project)
}

// ResolveType detects project markers and run.command before any first-run
// setup. Missing or invalid manifests are handled by the selected deploy path.
func ResolveType(dir, buildType string) (string, error) {
	cfg, _ := appconfig.LoadFromFile(filepath.Join(dir, "wendy.json"))
	return projectinput.ResolveBuildType(dir, buildType, cfg)
}

// WaitReadyError describes a run path that cannot report readiness yet.
func WaitReadyError(what string) error {
	return fmt.Errorf("--wait-ready is not supported for %s yet; it covers single-container image projects (Dockerfile, Containerfile, Stagefile, or Python) on WendyOS devices", what)
}

// CheckWaitReadyHost rejects the remote build path when a wait was requested.
func CheckWaitReadyHost(host string) error {
	if strings.TrimSpace(host) != "" {
		return WaitReadyError("remote builds (--build-host)")
	}
	return nil
}

// WaitReadyUnsupported lets hosts default to waiting only on supported paths.
// The deployment itself reports configuration and build type errors.
func WaitReadyUnsupported(dir, buildType string) error {
	host, _ := DefaultBuildHost()
	if err := CheckWaitReadyHost(host); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	defer root.Close()
	cfg, _, _ := readManifest(root)
	return checkWaitReady(dir, buildType, cfg)
}

// CheckWaitReady checks filesystem markers before device selection. If cfg is
// available it also checks multi-service and native command routing.
func CheckWaitReady(dir, buildType string, cfg *appconfig.AppConfig) error {
	if cfg == nil {
		kind, err := ResolveType(dir, buildType)
		if err != nil {
			return nil
		}
		return checkWaitReadyType(dir, kind, buildType)
	}
	return checkWaitReady(dir, buildType, cfg)
}

func checkWaitReady(dir, buildType string, cfg *appconfig.AppConfig) error {
	if err := checkWaitReadyConfig(cfg); err != nil {
		return err
	}
	kind, err := projectinput.ResolveBuildType(dir, buildType, cfg)
	if err != nil {
		return nil
	}
	return checkWaitReadyType(dir, kind, buildType)
}

func checkWaitReadyType(dir, kind, buildType string) error {
	switch kind {
	case "compose":
		return WaitReadyError("Compose projects")
	case "xcode":
		return WaitReadyError("Xcode projects")
	case "swift":
		if projectinput.NormalizeBuildType(buildType) == "swift" || !projectinput.HasContainerBuildFile(dir) {
			return WaitReadyError("Swift packages built without a Dockerfile or Containerfile")
		}
	}
	return nil
}

func checkWaitReadyConfig(cfg *appconfig.AppConfig) error {
	if cfg != nil {
		switch {
		case len(cfg.Services) > 0:
			return WaitReadyError("multi-service projects")
		case cfg.Run != nil && cfg.Run.Command != "":
			return WaitReadyError("native commands (run.command)")
		}
	}
	return nil
}
