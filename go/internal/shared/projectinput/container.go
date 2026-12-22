package projectinput

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/stagefile"
)

// GeneratedDockerfileName is the internal build artifact prepareDockerBuildFile
// writes for the canonical Stagefile (or for an auto-fixed Dockerfile copy).
// The writer, the build-file-detection exclusion, and the watch ignore list all
// key off this one name so they can't drift.
const GeneratedDockerfileName = "Dockerfile.generated"

// IsGeneratedBuildFileName reports whether name is one of the build artifacts
// the CLI itself writes into a project dir — "Dockerfile.generated" and every
// "Dockerfile.generated.<variant>".
//
// A prefix test rather than an equality test because the variant names are
// themselves valid container-build-file names ("Dockerfile.generated.prod"
// matches validDockerfileNameRe), so without this each compiled variant would
// reappear in the next run's picker as a rival user build file.
func IsGeneratedBuildFileName(name string) bool {
	return name == GeneratedDockerfileName || strings.HasPrefix(name, GeneratedDockerfileName+".")
}

// validDockerfileNameRe matches valid container build file names: "Dockerfile",
// "Containerfile", or either base name followed by a dot or hyphen and one or
// more safe characters.
var validDockerfileNameRe = regexp.MustCompile(`^(Dockerfile|Containerfile)([.\-][a-zA-Z0-9][a-zA-Z0-9._-]*)?$`)

// validComposeDockerfileNameRe matches the broader naming convention allowed by
// Docker Compose for the final path segment (e.g. "web.Dockerfile",
// "Containerfile", "Dockerfile.prod"). The allowlist rejects whitespace, shell
// metacharacters, and names starting with "-" that could be misread as CLI
// flags.
var validComposeDockerfileNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// ValidateDockerfileName checks a single build filename before path resolution.
func ValidateDockerfileName(name string) error {
	cleaned := filepath.Clean(name)
	if cleaned != filepath.Base(cleaned) {
		return invalidf("invalid container build file name %q: path separators are not allowed", name)
	}
	if strings.HasSuffix(cleaned, ".dockerignore") {
		return invalidf("invalid container build file name %q: .dockerignore files are not build files", cleaned)
	}
	// A Stagefile is a container build file too: --dockerfile is how a project
	// with several of them names one non-interactively (CI has no picker).
	if stagefile.IsSourceName(cleaned) {
		return nil
	}
	if !validDockerfileNameRe.MatchString(cleaned) {
		return invalidf("invalid container build file name %q: must be Dockerfile, Containerfile, a %s variant, or a dot/hyphen variant of either", cleaned, stagefile.SourceName)
	}
	return nil
}

// ValidateComposeDockerfileName validates a dockerfile name sourced from a
// Compose service config. It applies a broader allowlist than ValidateDockerfileName
// to accommodate names like "web.Dockerfile" and "Containerfile". Subpaths
// (e.g. "build/web.Dockerfile") are accepted because Compose configs may point
// at a Dockerfile in a subdirectory; only the final path segment is regex-checked
// here, and confinement plus regular-file checks are enforced separately by
// ConfinedDockerfilePath.
func ValidateComposeDockerfileName(name string) error {
	base := filepath.Base(name)
	if !validComposeDockerfileNameRe.MatchString(base) {
		return invalidf("invalid compose dockerfile name %q: must start with a letter or digit and contain only letters, digits, dots, underscores, or hyphens", base)
	}
	return nil
}

// IsContainerBuildFileName excludes generated files and ignore files from detection.
func IsContainerBuildFileName(name string) bool {
	if strings.HasSuffix(name, ".dockerignore") {
		return false
	}
	// Never a user-authored build file — it's the internal artifact
	// prepareDockerBuildFile writes and deliberately never deletes, so no
	// detection path (project-type, build options, provider fallback) may
	// treat it as a rival candidate on later runs.
	if IsGeneratedBuildFileName(name) {
		return false
	}
	return validDockerfileNameRe.MatchString(name)
}

// escapesBase reports whether a path returned by filepath.Rel walks outside
// the base directory. A plain prefix check on ".." is unsafe because directory
// names like "..cache" share that prefix without being a parent reference;
// only an exact ".." or a ".." segment followed by a separator counts as an
// escape.
func escapesBase(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ConfinedDockerfilePath resolves dockerfile relative to base, uses
// filepath.EvalSymlinks on both the base and the joined path to neutralise
// symlink-based escapes, then verifies (via filepath.Rel) that the resolved
// target lies within base. Returns the resolved absolute path on success.
func ConfinedDockerfilePath(base, dockerfile string) (string, error) {
	absBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", fmt.Errorf("resolving project directory: %w", err)
	}

	joined, err := filepath.Abs(filepath.Join(absBase, dockerfile))
	if err != nil {
		return "", fmt.Errorf("resolving dockerfile path: %w", err)
	}

	// Check containment before EvalSymlinks so that a non-existent path still
	// gets a clear "outside project" error rather than a confusing stat error.
	rel, err := filepath.Rel(absBase, joined)
	if err != nil || escapesBase(rel) {
		return "", invalidf("dockerfile %q must be within the project directory", dockerfile)
	}

	// Resolve symlinks and re-check to block symlink-based escapes.
	resolved, err := filepath.EvalSymlinks(joined)
	if err != nil {
		if os.IsNotExist(err) {
			return "", invalidf("dockerfile %q does not exist", dockerfile)
		}
		return "", fmt.Errorf("resolving dockerfile: %w", err)
	}
	rel, err = filepath.Rel(absBase, resolved)
	if err != nil || escapesBase(rel) {
		return "", invalidf("dockerfile %q must be within the project directory", dockerfile)
	}

	info, err := os.Lstat(resolved)
	if err != nil {
		return "", fmt.Errorf("stating dockerfile: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", invalidf("dockerfile %q is not a regular file", dockerfile)
	}

	return resolved, nil
}

// HasContainerBuildFile reports whether dir holds any docker build source
// (Stagefile, Dockerfile/Containerfile, or a variant of either) without the
// compile / write side effects resolveDockerfile now has — for callers that
// only need existence, not a build-ready filename.
func HasContainerBuildFile(dir string) bool {
	if len(stagefile.SourceNames(dir)) > 0 {
		return true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && IsContainerBuildFileName(e.Name()) {
			return true
		}
	}
	return false
}
