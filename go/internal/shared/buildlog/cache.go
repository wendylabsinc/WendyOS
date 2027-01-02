// Package buildlog manages retained Wendy Lite build logs.
package buildlog

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// An ISO date and filename-safe UTC time keep logs sortable on every platform.
const dateLayout = "2006-01-02T150405Z"
const retention = 5 * 24 * time.Hour

// Create opens a private log for a new build and reports pruning failures to warn.
func Create(warn func(error)) (*os.File, error) {
	return create(warn, os.Remove)
}

func create(warn func(error), remove func(string) error) (*os.File, error) {
	root, err := config.ConfigDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(root, "logs", "wendy-lite")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	now := time.Now()
	prune(dir, now.Add(-retention), warn, remove)
	return os.CreateTemp(dir, now.UTC().Format(dateLayout)+"-*.log")
}

func prune(dir string, cutoff time.Time, warn func(error), remove func(string) error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		warn(fmt.Errorf("could not scan Wendy Lite build logs in %q: %w", dir, err))
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasSuffix(name, ".log") || len(name) <= len(dateLayout) || name[len(dateLayout)] != '-' {
			continue
		}
		if _, err := time.Parse(dateLayout, name[:len(dateLayout)]); err != nil {
			continue
		}
		path := filepath.Join(dir, name)
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			warn(fmt.Errorf("could not inspect Wendy Lite build log %q: %w", path, err))
			continue
		}
		if info.Mode().IsRegular() && info.ModTime().Before(cutoff) {
			if err := remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				warn(fmt.Errorf("could not remove expired Wendy Lite build log %q: %w", path, err))
			}
		}
	}
}

// Finish closes the log and attempts to remove it after a successful capture and build.
// Removal failures are reported to warn.
func Finish(file *os.File, success bool, warn func(error)) error {
	if err := file.Close(); err != nil {
		return fmt.Errorf("closing build log: %w", err)
	}
	if success {
		if err := os.Remove(file.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			warn(fmt.Errorf("could not remove Wendy Lite build log %q: %w", file.Name(), err))
		}
	}
	return nil
}
