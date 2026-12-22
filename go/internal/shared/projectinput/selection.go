package projectinput

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/stagefile"
)

// BuildOption represents a detected build type in a project directory.
type BuildOption struct {
	Label string // display name shown in the picker
	Type  string // build type key: "docker", "swift", "python"
	File  string // the marker filename (e.g. "Dockerfile.production", "Package.swift")
}

// Selection contains either a resolved input or the remaining choices when
// a caller can present a picker. Defaulted reports an implicit choice among
// several container files, so front ends can tell users which file won.
type Selection struct {
	Selected  *BuildOption
	Choices   []BuildOption
	Defaulted bool
}

// SelectBuild applies an explicit filename, a requested build system or the
// conventional project defaults in that order. Unattended builds with no
// override preserve the CLI's first-variant fallback. An explicit Docker
// selection requires a conventional file or an unambiguous variant.
func SelectBuild(options []BuildOption, requestedType, requestedFile string, interactive bool) (Selection, error) {
	if strings.TrimSpace(requestedFile) != "" {
		file := filepath.Clean(requestedFile)
		for i := range options {
			if options[i].Type == "docker" && options[i].File == file {
				return Selection{Selected: &options[i]}, nil
			}
		}
		return Selection{}, fmt.Errorf("dockerfile %q not found; detected %s", requestedFile, strings.Join(buildOptionLabels(options), ", "))
	}
	explicit := strings.TrimSpace(requestedType) != ""
	if explicit {
		buildType := NormalizeBuildType(requestedType)
		if buildType == "" {
			return Selection{}, fmt.Errorf("build type must be one of docker, compose, swift, or python")
		}
		matches := OptionsForType(options, buildType)
		if len(matches) == 0 {
			return Selection{}, fmt.Errorf("build type %q is not available; detected %s", requestedType, strings.Join(buildOptionLabels(options), ", "))
		}
		options = matches
		if buildType != "docker" {
			return Selection{Selected: &options[0]}, nil
		}
	}
	switch len(options) {
	case 0:
		return Selection{}, fmt.Errorf("no build inputs detected")
	case 1:
		return Selection{Selected: &options[0]}, nil
	}
	hasLanguage := false
	dockerCount := 0
	for _, opt := range options {
		switch opt.Type {
		case "swift", "python":
			hasLanguage = true
		case "docker":
			dockerCount++
		}
	}
	preferred := PreferredContainerFile(options)
	if hasLanguage && preferred != nil && (dockerCount == 1 || !interactive) {
		return Selection{Selected: preferred}, nil
	}
	if interactive {
		return Selection{Choices: options}, nil
	}
	if dockerCount != len(options) {
		return Selection{}, fmt.Errorf("multiple build types detected (%s); run in an interactive terminal or remove extra build markers so that only one remains", strings.Join(buildOptionLabels(options), ", "))
	}
	if preferred == nil {
		if explicit {
			return Selection{}, fmt.Errorf("multiple container build files detected (%s); select a build file explicitly", strings.Join(buildOptionLabels(options), ", "))
		}
		preferred = &options[0]
	}
	return Selection{Selected: preferred, Defaulted: !explicit}, nil
}

// OptionsForType filters the detected inputs without reordering them.
func OptionsForType(options []BuildOption, buildType string) []BuildOption {
	var matches []BuildOption
	for _, option := range options {
		if option.Type == buildType {
			matches = append(matches, option)
		}
	}
	return matches
}

// buildOptionLabels returns the display names in detection order.
func buildOptionLabels(options []BuildOption) []string {
	labels := make([]string, 0, len(options))
	for _, option := range options {
		labels = append(labels, option.Label)
	}
	return labels
}

// NormalizeBuildType returns the canonical override key or an empty string.
func NormalizeBuildType(buildType string) string {
	switch strings.ToLower(strings.TrimSpace(buildType)) {
	case "docker", "swift", "python", "compose":
		return strings.ToLower(strings.TrimSpace(buildType))
	default:
		return ""
	}
}

// PreferredContainerFile returns the build file a project builds when
// nobody chose one: the canonical Stagefile, else the conventional Dockerfile or
// Containerfile. A project whose only build files are variants
// ("prod.stagefile.yaml", "Dockerfile.prod") has no such default and returns
// nil, so the caller asks instead of guessing.
func PreferredContainerFile(options []BuildOption) *BuildOption {
	for _, preferred := range []string{stagefile.SourceName, "Dockerfile", "Containerfile"} {
		for i := range options {
			if options[i].Type == "docker" && options[i].File == preferred {
				return &options[i]
			}
		}
	}
	return nil
}
