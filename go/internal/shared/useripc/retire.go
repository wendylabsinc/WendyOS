package useripc

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
)

// RetireStaleLoopbackIdentities removes legacy iOS loopback credentials left
// after a crash. Only call this on an iOS profile. The packet tunnel may still
// own a listener, so take its nonblocking broker lock before inspecting a file.
func RetireStaleLoopbackIdentities(profileDir string) error {
	dir := filepath.Join(profileDir, "sessions")
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("unsafe session directory")
	}
	if err := ValidateDirectory(dir); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		// sessionbroker.paths uses the first ten bytes of the identity hash.
		base, ok := strings.CutSuffix(entry.Name(), ".sock")
		if !ok || len(base) != 20 || !entry.Type().IsRegular() {
			continue
		}
		if _, err := hex.DecodeString(base); err != nil {
			continue
		}
		if err := retireLoopback(filepath.Join(dir, entry.Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func retireLoopback(path string) error {
	release, err := flock.Acquire(path+".lock", 0)
	if errors.Is(err, flock.ErrTimeout) {
		return nil
	}
	if err != nil {
		return err
	}
	defer release()
	data, err := readLoopbackFile(path)
	if err != nil {
		return err
	}
	defer clear(data)
	var old loopbackIdentity
	if json.Unmarshal(data, &old) != nil || len(old.Key) == 0 || len(old.Certificate) == 0 || old.Address == "" {
		return nil
	}
	return os.Remove(path)
}
