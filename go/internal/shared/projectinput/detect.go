// Package projectinput resolves project files without launching build tools.
package projectinput

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/stagefile"
)

// InvalidInput distinguishes configuration problems from filesystem errors.
type InvalidInput struct {
	Message          string
	UnknownBuildType bool
}

func (e *InvalidInput) Error() string { return e.Message }

func invalidf(format string, args ...any) error {
	return &InvalidInput{Message: fmt.Sprintf(format, args...)}
}

// FindXcodeProject returns a single project name, an empty name if absent,
// or an error when the directory contains ambiguous inputs.
func FindXcodeProject(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("reading directory %s: %w", dir, err)
	}
	var found []string
	for _, e := range entries {
		if e.IsDir() && strings.HasSuffix(e.Name(), ".xcodeproj") {
			found = append(found, e.Name())
		}
	}
	switch len(found) {
	case 0:
		return "", nil
	case 1:
		return found[0], nil
	default:
		return "", fmt.Errorf(
			"multiple .xcodeproj directories found (%s); remove all but one or specify a project with -project",
			strings.Join(found, ", "),
		)
	}
}

// DetectType determines the project type from the directory contents.
//
// Precedence: compose > Stagefile/Dockerfile/Containerfile > Package.swift > *.xcodeproj > Python markers > ESP-IDF markers.
func DetectType(dir string) (string, error) {
	return detectType(dir, nil)
}

func detectType(dir string, read func(string) ([]byte, error)) (string, error) {
	for _, name := range composeFileNames {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return "compose", nil
		}
	}
	if len(stagefile.SourceNames(dir)) > 0 {
		return "docker", nil
	}
	// Check base build files first (fast path), then any variant.
	for _, name := range []string{"Dockerfile", "Containerfile"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return "docker", nil
		}
	}
	if entries, readErr := os.ReadDir(dir); readErr == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if IsContainerBuildFileName(name) {
				return "docker", nil
			}
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "Package.swift")); err == nil {
		return "swift", nil
	}
	xp, err := FindXcodeProject(dir)
	if err != nil {
		return "", err
	}
	if xp != "" {
		return "xcode", nil
	}
	if _, err := os.Stat(filepath.Join(dir, "requirements.txt")); err == nil {
		return "python", nil
	}
	if _, err := os.Stat(filepath.Join(dir, "setup.py")); err == nil {
		return "python", nil
	}
	if _, err := os.Stat(filepath.Join(dir, "pyproject.toml")); err == nil {
		return "python", nil
	}
	idf, err := isESPIDFProject(dir, read)
	if err != nil {
		return "", err
	}
	if idf {
		return "esp-idf", nil
	}
	return "unknown", nil
}

// BuildOptions finds all buildable project markers in the given directory.
// Unlike DetectType, this returns ALL options rather than the first match,
// including multiple container build files (Dockerfile, Containerfile, and variants).
func BuildOptions(dir string) []BuildOption {
	var options []BuildOption

	// Find compose files.
	for _, name := range composeFileNames {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			options = append(options, BuildOption{
				Label: name + " (Compose)",
				Type:  "compose",
				File:  name,
			})
			break
		}
	}

	// Stagefiles — the most specific, most intentional signal in a project
	// (nobody has one by accident), so detected ahead of any plain
	// Dockerfile/Containerfile that also happens to be present.
	//
	// Every variant is listed, not just the canonical build.stagefile.yaml.
	// Container build files have always been enumerated by pattern, so a project
	// with Dockerfile.prod/Dockerfile.gpu saw all of them in the picker while its
	// Stagefiles were matched by one hard-coded filename and stayed invisible.
	// SourceNames orders the family canonical-first.
	for _, name := range stagefile.SourceNames(dir) {
		options = append(options, BuildOption{
			Label: name + " (Stagefile)",
			Type:  "docker",
			File:  name,
		})
	}

	// Find all container build files.
	entries, err := os.ReadDir(dir)
	if err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if IsContainerBuildFileName(name) {
				options = append(options, BuildOption{
					Label: name,
					Type:  "docker",
					File:  name,
				})
			}
		}
	}

	if _, err := os.Stat(filepath.Join(dir, "Package.swift")); err == nil {
		options = append(options, BuildOption{
			Label: "Package.swift (Swift)",
			Type:  "swift",
			File:  "Package.swift",
		})
	}

	// Xcode — one entry per .xcodeproj found (independent of Package.swift).
	if err == nil { // entries was read above
		for _, e := range entries {
			if e.IsDir() && strings.HasSuffix(e.Name(), ".xcodeproj") {
				options = append(options, BuildOption{
					Label: e.Name() + " (Xcode)",
					Type:  "xcode",
					File:  e.Name(),
				})
			}
		}
	}

	// Python — only add once even if multiple markers exist.
	for _, marker := range []string{"requirements.txt", "pyproject.toml", "setup.py"} {
		if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
			options = append(options, BuildOption{
				Label: marker + " (Python)",
				Type:  "python",
				File:  marker,
			})
			break
		}
	}

	return options
}

// ResolveBuildType checks project markers and the supplied manifest. A nil
// manifest permits detection in Compose projects without a companion file.
func ResolveBuildType(dir, requestedType string, cfg *appconfig.AppConfig) (string, error) {
	return ResolveBuildTypeWithReader(dir, requestedType, cfg, nil)
}

// ResolveBuildTypeWithReader lets validation bound the CMake probe. A nil
// reader keeps the usual best-effort detection for build callers.
func ResolveBuildTypeWithReader(dir, requestedType string, cfg *appconfig.AppConfig, read func(string) ([]byte, error)) (string, error) {
	if cfg != nil && cfg.Run != nil && cfg.Run.Command != "" {
		if requestedType != "" {
			return "", invalidf("run.command cannot be combined with --build-type")
		}
		return "native-process", nil
	}
	if strings.TrimSpace(requestedType) == "" {
		return detectType(dir, read)
	}

	buildType := NormalizeBuildType(requestedType)
	if buildType != "docker" && buildType != "swift" && buildType != "python" && buildType != "compose" {
		return "", &InvalidInput{Message: fmt.Sprintf("invalid value %q for --build-type: must be one of docker, swift, python, or compose", requestedType), UnknownBuildType: true}
	}

	switch buildType {
	case "compose":
		for _, name := range composeFileNames {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				return "compose", nil
			}
		}
	case "docker":
		if len(stagefile.SourceNames(dir)) > 0 {
			return "docker", nil
		}
		// Accept Dockerfile/Containerfile and dot/hyphen variants.
		entries, readErr := os.ReadDir(dir)
		if readErr != nil {
			for _, base := range []string{"Dockerfile", "Containerfile"} {
				marker := filepath.Join(dir, base)
				if _, err := os.Stat(marker); err == nil {
					return "docker", nil
				} else if !os.IsNotExist(err) {
					return "", fmt.Errorf("checking for %s: %w", marker, err)
				}
			}
		} else {
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				name := e.Name()
				if IsContainerBuildFileName(name) {
					return "docker", nil
				}
			}
		}
	case "swift":
		marker := filepath.Join(dir, "Package.swift")
		if _, err := os.Stat(marker); err == nil {
			return "swift", nil
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("checking for %s: %w", marker, err)
		}
	case "python":
		for _, marker := range []string{"requirements.txt", "pyproject.toml", "setup.py"} {
			path := filepath.Join(dir, marker)
			if _, err := os.Stat(path); err == nil {
				return "python", nil
			} else if !os.IsNotExist(err) {
				return "", fmt.Errorf("checking for %s: %w", path, err)
			}
		}
	}

	return "", invalidf("build type %q is not available in %s", requestedType, dir)
}

// ResolvePlatform determines the target platform string from the user's
// wendy.json platform field, the agent's OS, and the agent's CPU architecture.
//
// Rules:
//   - If cfgPlatform is a full "os/arch" string, use it as-is.
//   - If cfgPlatform is OS-only (e.g., "linux" or "darwin"), append the agent arch.
//   - If cfgPlatform is empty, default to Linux with the agent architecture.
//   - "wendyos" is a compatibility alias for "linux" and is normalized before
//     passing the platform to container builders.
func ResolvePlatform(cfgPlatform, agentOS, agentArch string) string {
	if cfgPlatform == "" {
		return appconfig.PlatformLinux + "/" + agentArch
	}
	if i := strings.IndexByte(cfgPlatform, '/'); i >= 0 {
		return normalizePlatformOS(cfgPlatform[:i]) + cfgPlatform[i:]
	}
	// OS-only: append agent architecture.
	return normalizePlatformOS(cfgPlatform) + "/" + agentArch
}

func normalizePlatformOS(os string) string {
	if strings.EqualFold(os, appconfig.PlatformWendyOS) {
		return appconfig.PlatformLinux
	}
	return os
}

// isESPIDFProject reports whether dir contains an ESP-IDF project.
//
// A directory is considered an ESP-IDF project when it contains an sdkconfig
// (or sdkconfig.defaults) file, or a top-level CMakeLists.txt that includes
// the IDF build system entry point (project.cmake resolved via IDF_PATH or
// an esp-idf directory). A plain CMakeLists.txt without such an include is
// not enough, so generic CMake projects are not misclassified.
func isESPIDFProject(dir string, read func(string) ([]byte, error)) (bool, error) {
	for _, name := range []string{"sdkconfig", "sdkconfig.defaults"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true, nil
		}
	}
	cmake := filepath.Join(dir, "CMakeLists.txt")
	info, err := os.Stat(cmake)
	if err != nil || !info.Mode().IsRegular() {
		return false, nil
	}
	var content []byte
	if read == nil {
		content, err = os.ReadFile(cmake)
		if err != nil {
			return false, nil
		}
	} else {
		content, err = read(cmake)
		if err != nil {
			return false, err
		}
	}
	if !bytes.Contains(content, []byte("project.cmake")) {
		return false, nil
	}
	// Require the include path to reference an IDF install, e.g.
	// include($ENV{IDF_PATH}/tools/cmake/project.cmake) or a path
	// containing an esp-idf directory.
	return bytes.Contains(content, []byte("IDF_PATH")) ||
		bytes.Contains(content, []byte("esp-idf")), nil
}
