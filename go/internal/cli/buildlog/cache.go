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

// Create prunes expired logs and opens a private log for a new build.
func Create() (*os.File, error) {
	root, err := config.ConfigDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(root, "logs", "wendy-lite")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	now := time.Now()
	if err := prune(dir, now.Add(-retention)); err != nil {
		return nil, err
	}
	return os.CreateTemp(dir, now.UTC().Format(dateLayout)+"-*.log")
}

func prune(dir string, cutoff time.Time) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasSuffix(name, ".log") || len(name) <= len(dateLayout) || name[len(dateLayout)] != '-' {
			continue
		}
		if _, err := time.Parse(dateLayout, name[:len(dateLayout)]); err != nil {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() && info.ModTime().Before(cutoff) {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// Finish closes the log, removing it after a successful capture and build.
func Finish(file *os.File, success bool) error {
	if err := file.Close(); err != nil {
		return fmt.Errorf("closing build log: %w", err)
	}
	if success {
		return os.Remove(file.Name())
	}
	return nil
}
