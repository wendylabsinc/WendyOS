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
	Config        = "config.json"
	LocalKey      = "local-operator-key.pem"
	marker        = ".wendy-profile-v1"
	stagingPrefix = ".wendy-sealed-"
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

// ProtectObsolete seals private remnants after iOS has moved to the shared
// profile. This directory must never supply an active login during this pass.
func ProtectObsolete(dir string) error {
	if !Enabled() {
		return nil
	}
	return platform.migrate(dir, remnant)
}

type recordMode uint8

const (
	legacy recordMode = iota
	verifyOnly
	remnant
)

func (p protector) prepare(dir string) error {
	return p.migrate(dir, legacy)
}

func (p protector) migrate(dir string, mode recordMode) error {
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
	if !fresh && mode != remnant {
		mode = verifyOnly
		value, err := p.reveal(marker, proof)
		if err != nil || !bytes.Equal(value, []byte(marker)) {
			return ErrUnavailable
		}
	}
	for _, name := range []string{Config, LocalKey} {
		if err := p.upgrade(dir, name, mode); err != nil {
			return fmt.Errorf("protecting %s: %w", name, err)
		}
	}
	if mode == verifyOnly {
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
			if strings.HasPrefix(entry.Name(), stagingPrefix) {
				if err := removeStaging(sessionDir, entry); err != nil {
					return err
				}
			} else if strings.HasSuffix(entry.Name(), ".tlssession") || strings.Contains(entry.Name(), ".tmp") {
				ticketMode := mode
				if !strings.HasSuffix(entry.Name(), ".tlssession") {
					ticketMode = remnant
				}
				if err := p.upgrade(dir, "tls-sessions/"+entry.Name(), ticketMode); err != nil {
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
	if mode == remnant {
		return nil
	}
	return p.replace(filepath.Join(dir, marker), marker, []byte(marker))
}

// Only migration writes use this prefix, always while holding config.lock.
// The final record remains authoritative until rename, even for a full blob.
func removeStaging(root string, entry os.DirEntry) error {
	if !entry.Type().IsRegular() {
		return ErrUnavailable
	}
	return os.Remove(filepath.Join(root, entry.Name()))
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
		if strings.HasPrefix(entry.Name(), stagingPrefix) {
			if err := removeStaging(root, entry); err != nil {
				return err
			}
		} else if strings.HasPrefix(entry.Name(), ".pem-tmp-") || strings.HasPrefix(entry.Name(), ".local-operator-key-") {
			if err := p.upgrade(dir, filepath.Join(subdir, entry.Name()), remnant); err != nil {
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

func (p protector) upgrade(dir, name string, mode recordMode) error {
	data, err := readRegular(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer clear(data)
	// A fragment can contain arbitrary bytes, including a partial sealed
	// write for another purpose. Keep it recoverable without interpreting
	// its contents as a login or a private key.
	if mode == remnant {
		purpose := name
		if name == Config || name == LocalKey {
			// Never let an unvalidated private copy become an active record.
			purpose = "obsolete/" + name
		}
		if bytes.HasPrefix(data, []byte(header)) {
			plain, err := p.reveal(purpose, data)
			clear(plain)
			if err == nil {
				return nil
			}
			if purpose != name {
				plain, err = p.reveal(name, data)
				clear(plain)
				if err == nil {
					return nil
				}
			}
		}
		return p.replace(filepath.Join(dir, name), purpose, data)
	}
	if bytes.HasPrefix(data, []byte("WENDY-VAULT:")) || mode == verifyOnly {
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
	return p.replace(filepath.Join(dir, name), name, data)
}

func (p protector) replace(path, purpose string, data []byte) error {
	blob, err := p.protect(purpose, data)
	if err != nil {
		return err
	}
	check, err := p.reveal(purpose, blob)
	defer clear(check)
	if err != nil || !bytes.Equal(check, data) {
		return ErrUnavailable
	}
	return atomicfile.WriteWithTempPrefix(path, blob, 0600, stagingPrefix)
}
