package optimize

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// LoadConfig loads wendy.json from dir, returning (nil, "") when absent.
func LoadConfig(dir string) (*appconfig.AppConfig, string) {
	p := filepath.Join(dir, "wendy.json")
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, ""
	}
	cfg, err := appconfig.LoadFromBytes(data)
	if err != nil {
		return nil, string(data)
	}
	return cfg, string(data)
}

// OptimizedDockerfile returns an in-memory copy only when an additive fix
// applies to the selected file. A missing or unrecognized target, an analysis
// failure, or no changes leave the caller's original build inputs in use.
// This function never writes project files.
func OptimizedDockerfile(dir, dockerfile string, cfg *appconfig.AppConfig) ([]byte, bool) {
	targets, err := DiscoverTargets(dir, cfg, "arm64")
	if err != nil {
		return nil, false
	}
	path := filepath.Join(dir, dockerfile)
	for _, target := range targets {
		if target.Dockerfile == nil || target.Dockerfile.Path != path {
			continue
		}
		findings := SafeAutoApplyFindings(Analyze([]Target{target}, DefaultAnalyzers()))
		if len(findings) == 0 {
			return nil, false
		}
		lines, applied := ApplyFixesToLines(target.Dockerfile.Lines, findings)
		for _, fix := range applied {
			if fix.Applied {
				return []byte(strings.Join(lines, "\n") + "\n"), true
			}
		}
		break
	}
	return nil, false
}
