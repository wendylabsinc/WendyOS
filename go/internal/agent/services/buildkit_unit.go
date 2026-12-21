package services

import (
	"context"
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

// SyncBuildkit starts WendyOS's BuildKit if the builder role is on and stops it
// if not. It does nothing on a host without the unit or with the unit masked.
// It takes no context: an interrupted command must not leave the two out of step.
func SyncBuildkit(configPath string) error {
	buildkitUnitMu.Lock()
	defer buildkitUnitMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), buildkitUnitTimeout)
	defer cancel()

	state, err := systemctlFn(ctx, "show", "-p", "LoadState", "--value", buildkitUnit)
	if err != nil || strings.TrimSpace(string(state)) != "loaded" {
		return ctx.Err()
	}
	verb := "stop"
	if _, err := os.Stat(filepath.Join(configPath, buildHostEnabledFile)); err == nil {
		verb = "start"
	}
	if out, err := systemctlFn(ctx, verb, buildkitUnit); err != nil {
		return fmt.Errorf("systemctl %s %s: %w: %s", verb, buildkitUnit, err, strings.TrimSpace(string(out)))
	}
	return nil
}
