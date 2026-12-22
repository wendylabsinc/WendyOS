package project

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

type Template string

const (
	Python Template = "python"
	Swift  Template = "swift"
	Docker Template = "docker"
)

// Scaffold creates starter sources in an existing directory. It never overwrites
// files. Use Edit separately to supply the desired manifest and entitlements.
// A target of "wendy-lite" selects the embedded Swift package dependency.
func Scaffold(dir, appID, target string, kind Template, notify func(string)) error {
	if err := appconfig.ValidateAppID(appID); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if notify == nil {
		notify = func(string) {}
	}
	switch kind {
	case Python:
		return initPythonUVProject(root, appID, notify)
	case Swift:
		return initSwiftProject(root, appID, target, notify)
	case Docker:
		return initDockerProject(root, appID, notify)
	default:
		return fmt.Errorf("unknown project template %q", kind)
	}
}

func createFile(root *os.Root, path string, data []byte, mode os.FileMode) error {
	f, err := root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// pythonPackageName converts an app ID to a valid Python package name
// by replacing hyphens and dots with underscores.
func pythonPackageName(appID string) string {
	r := strings.NewReplacer("-", "_", ".", "_", " ", "_")
	return r.Replace(appID)
}

func initPythonUVProject(root *os.Root, appID string, notify func(string)) error {
	pkgName := pythonPackageName(appID)

	// Create pyproject.toml for uv.
	pyprojectPath := filepath.Join("pyproject.toml")
	if _, err := root.Stat(pyprojectPath); os.IsNotExist(err) {
		content := fmt.Sprintf(`[project]
name = "%s"
version = "0.1.0"
requires-python = ">=3.11"
dependencies = []

[project.scripts]
%s = "%s:main"

# A build system makes uv install the package, and with it the script above
# that the Dockerfile's CMD runs. Without one, uv treats the project as
# "virtual" and 'uv run %s' fails with "Failed to spawn".
[build-system]
requires = ["hatchling"]
build-backend = "hatchling.build"
`, appID, pkgName, pkgName, pkgName)

		if err := createFile(root, pyprojectPath, []byte(content), 0o644); err != nil {
			return fmt.Errorf("creating pyproject.toml: %w", err)
		}
	}

	// Create source package.
	srcDir := filepath.Join(pkgName)
	if err := root.MkdirAll(srcDir, 0o755); err != nil {
		return fmt.Errorf("creating source directory: %w", err)
	}

	initPath := filepath.Join(srcDir, "__init__.py")
	if _, err := root.Stat(initPath); os.IsNotExist(err) {
		content := fmt.Sprintf(`"""
%s - A Wendy Edge Application
"""

import signal
import sys


def _signal_handler(sig, frame):
    print("Shutting down gracefully...")
    sys.exit(0)


def main():
    signal.signal(signal.SIGINT, _signal_handler)
    signal.signal(signal.SIGTERM, _signal_handler)

    print("Hello from %s!")


if __name__ == "__main__":
    main()
`, appID, appID)

		if err := createFile(root, initPath, []byte(content), 0o644); err != nil {
			return fmt.Errorf("creating __init__.py: %w", err)
		}
	}

	// Create Dockerfile using uv.
	dockerPath := filepath.Join("Dockerfile")
	if _, err := root.Stat(dockerPath); os.IsNotExist(err) {
		content := fmt.Sprintf(`FROM ghcr.io/astral-sh/uv:python3.12-bookworm-slim

WORKDIR /app

# Install dependencies first for better caching. uv.lock is optional: with a
# committed lock the build is reproducible (--frozen); without one (a fresh
# scaffold), uv resolves from pyproject.toml. Run 'uv lock' and commit
# uv.lock to pin dependency versions.
COPY pyproject.toml uv.lock* ./
RUN if [ -f uv.lock ]; then uv sync --frozen --no-install-project; else uv sync --no-install-project; fi

# Copy application code
COPY . .
RUN if [ -f uv.lock ]; then uv sync --frozen; else uv sync; fi

# --no-sync: the build above already installed the project. Without it, uv
# re-checks the install on every container start, finds it stale (image
# layers don't keep file ctimes) and rebuilds it, which needs network access.
CMD ["uv", "run", "--no-sync", "%s"]
`, pkgName)

		if err := createFile(root, dockerPath, []byte(content), 0o644); err != nil {
			return fmt.Errorf("creating Dockerfile: %w", err)
		}
	}

	notify("Created pyproject.toml, source package, and Dockerfile (using uv)")
	return nil
}

func initSwiftProject(root *os.Root, appID, target string, notify func(string)) error {
	pkgPath := filepath.Join("Package.swift")
	if _, err := root.Stat(pkgPath); err == nil {
		return nil
	}

	var content string
	if target == "wendy-lite" {
		content = fmt.Sprintf(`// swift-tools-version:6.2
import PackageDescription

let package = Package(
    name: "%s",
    dependencies: [
        .package(url: "https://github.com/wendylabsinc/wendy-lite", branch: "main"),
    ],
    targets: [
        .executableTarget(
            name: "%s",
            dependencies: [
                .product(name: "WendyLite", package: "wendy-lite"),
            ]
        ),
    ]
)
`, appID, appID)
	} else {
		content = fmt.Sprintf(`// swift-tools-version:6.2
import PackageDescription

let package = Package(
    name: "%s",
    targets: [
        .executableTarget(name: "%s"),
    ]
)
`, appID, appID)
	}

	if err := createFile(root, pkgPath, []byte(content), 0o644); err != nil {
		return fmt.Errorf("creating Package.swift: %w", err)
	}

	srcDir := filepath.Join("Sources", appID)
	if err := root.MkdirAll(srcDir, 0o755); err != nil {
		return fmt.Errorf("creating source directory: %w", err)
	}

	mainContent := fmt.Sprintf("print(\"Hello from %s!\")\n", appID)
	if err := createFile(root, filepath.Join(srcDir, "main.swift"), []byte(mainContent), 0o644); err != nil {
		return fmt.Errorf("creating main.swift: %w", err)
	}

	notify("Created Package.swift and source files")
	return nil
}

func initDockerProject(root *os.Root, appID string, notify func(string)) error {
	dockerPath := filepath.Join("Dockerfile")
	if _, err := root.Stat(dockerPath); err == nil {
		return nil
	}

	content := fmt.Sprintf(`FROM ubuntu:22.04
WORKDIR /app
# Add your application here
CMD ["echo", "Hello from %s!"]
`, appID)

	if err := createFile(root, dockerPath, []byte(content), 0o644); err != nil {
		return fmt.Errorf("creating Dockerfile: %w", err)
	}

	notify("Created Dockerfile")
	return nil
}
