package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// buildkitUnit is the BuildKit service WendyOS ships, not an administrator's own
// buildkit.service.
const buildkitUnit = "wendyos-buildkit.service"

const buildkitUnitTimeout = 60 * time.Second

var buildkitUnitMu sync.Mutex

// What builds leave behind; overridable in tests. The cache belongs to WendyOS's
// BuildKit alone, see its buildkitd.toml.
var (
	buildContextsDir = defaultBuildStateDir
	buildCacheDir    = "/data/wendyos-buildkit"
)

// SyncBuildkit starts WendyOS's BuildKit if the builder role is on and stops it
// if not. It leaves BuildKit alone on a host without the unit or with the unit
// masked. After a change of owner it first removes what past builds left behind.
// It takes no context: an interrupted command must not leave the two out of step.
func SyncBuildkit(configPath string) error {
	buildkitUnitMu.Lock()
	defer buildkitUnitMu.Unlock()

	state, err := runSystemctl("show", "-p", "LoadState", "--value", buildkitUnit)
	// Only WendyOS has the cache directory, and there this is worth a retry.
	if errors.Is(err, context.DeadlineExceeded) || err != nil && fileExists(buildCacheDir) {
		return err
	}
	state = strings.TrimSpace(state)

	if marker := filepath.Join(configPath, buildDataStaleFile); fileExists(marker) {
		// A masked unit may still be running.
		if err == nil && state != "not-found" {
			if _, err := runSystemctl("stop", buildkitUnit); err != nil {
				return err
			}
		}
		for _, dir := range []string{buildContextsDir, buildCacheDir} {
			if err := emptyDir(dir); err != nil {
				return fmt.Errorf("removing past builds: %w", err)
			}
		}
		if err := os.Remove(marker); err != nil {
			return err
		}
	}
	if err != nil || state != "loaded" {
		return nil
	}
	verb := "stop"
	if fileExists(filepath.Join(configPath, buildHostEnabledFile)) {
		verb = "start"
	}
	_, err = runSystemctl(verb, buildkitUnit)
	return err
}

// emptyDir keeps the directory itself, which may be a link or a mount point.
func emptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func runSystemctl(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), buildkitUnitTimeout)
	defer cancel()
	out, err := systemctlFn(ctx, args...)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		return "", fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}
