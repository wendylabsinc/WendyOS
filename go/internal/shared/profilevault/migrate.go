package profilevault

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/atomicfile"
	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
)

const (
	Config   = "config.json"
	LocalKey = "local-operator-key.pem"
	marker   = ".wendy-profile-v1"
)

// Prepare serializes upgrades with config.Update in the app and extension.
// Verify each sealed file with a fresh read through the platform provider
// before atomic replacement. A crash can leave a mix of formats. The marker
// is written last, so the next launch can resume without a plaintext backup.
func Prepare(dir string) error {
	if !Enabled() {
		return nil
	}
	return platform.prepare(dir)
}

func (p protector) prepare(dir string) error {
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("mobile profile directory must be absolute")
	}
	release, err := flock.Acquire(filepath.Join(dir, "config.lock"), 10*time.Second)
	if err != nil {
		return fmt.Errorf("locking protected profile: %w", err)
	}
	defer release()
	proof, err := readRegular(filepath.Join(dir, marker))
	fresh := errors.Is(err, os.ErrNotExist)
	if err != nil && !fresh {
		return err
	}
	if !fresh {
		value, err := p.reveal(marker, proof)
		if err != nil || !bytes.Equal(value, []byte(marker)) {
			return ErrUnavailable
		}
	}
	for _, name := range []string{Config, LocalKey} {
		if err := p.upgrade(dir, name, fresh); err != nil {
			return fmt.Errorf("protecting %s: %w", name, err)
		}
	}
	if !fresh {
		return nil
	}
	// Session tickets from older builds are secret, but optional. Preserve
	// existing records, and never follow an external directory or link.
	sessionDir := filepath.Join(dir, "tls-sessions")
	if info, err := os.Lstat(sessionDir); err == nil {
		if !info.IsDir() {
			return ErrUnavailable
		}
		entries, err := os.ReadDir(sessionDir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".tlssession") || strings.Contains(entry.Name(), ".tmp") {
				if err := p.upgrade(dir, "tls-sessions/"+entry.Name(), true); err != nil {
					return err
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Legacy iOS broker writes used the same atomic file helper.
	if err := p.protectFragments(dir, "sessions"); err != nil {
		return err
	}
	if err := p.protectFragments(dir, ""); err != nil {
		return err
	}
	return p.replace(dir, marker, []byte(marker))
}

func (p protector) protectFragments(dir, subdir string) error {
	root := filepath.Join(dir, subdir)
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return ErrUnavailable
	}
	// Crashes during old atomic writes can leave private material outside
	// the main file. Protect those remnants without deleting recoverable data.
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".pem-tmp-") || strings.HasPrefix(entry.Name(), ".local-operator-key-") {
			if err := p.upgrade(dir, filepath.Join(subdir, entry.Name()), true); err != nil {
				return err
			}
		}
	}
	return nil
}

func readRegular(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrUnavailable
	}
	return os.ReadFile(path)
}

func (p protector) upgrade(dir, name string, allowLegacy bool) error {
	data, err := readRegular(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer clear(data)
	if bytes.HasPrefix(data, []byte("WENDY-VAULT:")) || !allowLegacy {
		plain, err := p.reveal(name, data)
		clear(plain)
		return err
	}
	switch name {
	case Config:
		if len(data) == 0 || !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) || !json.Valid(data) {
			return ErrUnavailable
		}
	case LocalKey:
		block, rest := pem.Decode(data)
		if block == nil || !strings.HasSuffix(block.Type, "PRIVATE KEY") || len(bytes.TrimSpace(rest)) != 0 {
			return ErrUnavailable
		}
		clear(block.Bytes)
	}
	return p.replace(dir, name, data)
}

func (p protector) replace(dir, name string, data []byte) error {
	blob, err := p.protect(name, data)
	if err != nil {
		return err
	}
	check, err := p.reveal(name, blob)
	defer clear(check)
	if err != nil || !bytes.Equal(check, data) {
		return ErrUnavailable
	}
	return atomicfile.Write(filepath.Join(dir, name), blob, 0600)
}
