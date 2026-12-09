package config

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
)

// LoadCLIUpdates reads nightly state separately because older stable CLIs
// discard unknown config.json fields whenever they save settings.
func (c *Config) LoadCLIUpdates(channel string) (*CLIUpdateCache, error) {
	if channel != "nightly" {
		return &c.CLIUpdateCache, nil
	}
	dir, err := ConfigDir()
	if err != nil {
		return nil, err
	}
	return readNightlyCLIUpdates(filepath.Join(dir, nightlyCLIUpdateFile))
}

const nightlyCLIUpdateFile = "nightly-cli-update.json"

func readNightlyCLIUpdates(path string) (*CLIUpdateCache, error) {
	var cache CLIUpdateCache
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &cache, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &cache); err != nil {
		return nil, err
	}
	return &cache, nil
}

// UpdateNightlyCLIUpdates serializes changes from concurrent CLI and MCP processes.
func UpdateNightlyCLIUpdates(ctx context.Context, change func(*CLIUpdateCache)) error {
	dir, err := ConfigDir()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, nightlyCLIUpdateFile)
	deadline, ok := ctx.Deadline()
	timeout := updateLockTimeout
	if ok {
		timeout = time.Until(deadline)
	}
	unlock, err := flock.Acquire(path+".lock", timeout)
	if err != nil {
		return err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	cache, err := readNightlyCLIUpdates(path)
	if err != nil {
		return err
	}
	change(cache)
	data, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return err
	}
	return writeConfigFile(path, data)
}
