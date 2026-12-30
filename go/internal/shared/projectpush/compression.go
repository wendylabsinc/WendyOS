package projectpush

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/chunkupload"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
	"github.com/wendylabsinc/wendy/go/internal/shared/version"
)

const (
	// CompressionEnv selects the WriteChunks compression: auto (the
	// default), gzip or none. See ChooseConfig.
	CompressionEnv = "WENDY_CHUNK_COMPRESSION"

	// StallTimeout is how long uncompressed WriteChunks streams may sit
	// open with no progress before the push reconnects and retries with gzip.
	// It exceeds the 17–27 s NVMe write stalls seen on an Orin Nano (WDY-3210).
	// A false positive costs more than that one retry: rememberChunkUploadStall
	// keeps the device on gzip for StallMemory (30 days), so pick this
	// generously rather than risk flagging a merely slow — not wedged — link.
	StallTimeout = 30 * time.Second

	// StallMemory is how long a device that stalled uncompressed stays
	// on gzip.
	StallMemory = 30 * 24 * time.Hour

	// StallMemoryDays is StallMemory expressed the way the fallback
	// notices word it. A const (rather than computing it at print time) keeps
	// the two notices (chunkresume.go and noteComposeChunkStall) and this
	// value from drifting apart the way a hard-coded "30 days" in each string
	// could.
	StallMemoryDays = int(StallMemory / (24 * time.Hour))

	// firstUncompressedChunkOSVersion is the first WendyOS that auto sends
	// uncompressed chunks to. #1765's link stall was reproduced on 0.18.2.
	firstUncompressedChunkOSVersion = "0.19.0"
)

// Config is how one chunk push sends its WriteChunks messages.
type Config struct {
	Compressor   string        // chunkupload.Gzip, or "" for uncompressed
	StallTimeout time.Duration // > 0 runs the stall watchdog; set only when uncompressed
	StallKey     string        // the device's stall-memory key; "" records nothing
}

// gzipConfig selects gzip without a stall watchdog. It is used over
// cloud tunnels, for old or unknown WendyOS, after a stall, and by callers
// that do not know their device.
var gzipConfig = Config{Compressor: chunkupload.Gzip}

// Describe names the config for the WENDY_TIMING tuning line.
func (c Config) Describe() string {
	if c.Compressor != "" {
		return c.Compressor
	}
	return fmt.Sprintf("uncompressed, stall watchdog %s", c.StallTimeout)
}

// Target is what the compression policy knows about a push.
type Target struct {
	Tunnel    bool   // a Cloud tunnel: bandwidth-bound, so gzip pays for itself
	OSVersion string // the agent's os_version, "" when unknown
	DeviceKey string // deviceFingerprintKey, "" when unknown
	// DirectLink is true only when the device is reached at a link-local
	// address (USB-C NCM, or a direct cable with no DHCP server). Uncompressed
	// was measured about 15% faster than gzip there (WDY-3211, Orin Nano over
	// USB-C at 347 MB/s). A routable LAN or Wi-Fi hop has no matching
	// measurement — a compressible layer could go 2-3x slower uncompressed —
	// so auto keeps gzip there until the hardware matrix covers it.
	DirectLink bool
}

// StallKey identifies the device and its OS for the stall memory, so an OS
// update gives the device a fresh chance at uncompressed uploads.
func (t Target) StallKey() string {
	if t.DeviceKey == "" {
		return ""
	}
	return t.DeviceKey + "@" + t.OSVersion
}

// ChooseConfig applies WENDY_CHUNK_COMPRESSION. gzip and none force
// that choice; anything else is auto, which sends uncompressed only to a
// device reached at a link-local address (t.DirectLink — USB-C NCM, or a
// direct cable with no DHCP) running WendyOS 0.19.0 or later with no recent
// stall, and picks gzip for everything else: a Cloud tunnel, a routable LAN
// or Wi-Fi hop the hardware matrix hasn't measured, WendyOS before 0.19.0 or
// an unknown version, and a device that stalled uncompressed within
// StallMemory. On a direct USB-C link to an Orin Nano, device-side
// gunzip (78 MB/s per core) was the upload's bottleneck (WDY-3211); the same
// tradeoff has not been measured off that link, so auto stays conservative
// there (WDY-3211 final-review fix wave, I1).
func ChooseConfig(mode string, t Target, stalledRecently func(key string) bool) Config {
	uncompressed := Config{StallTimeout: StallTimeout, StallKey: t.StallKey()}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "gzip":
		return gzipConfig
	case "none":
		return uncompressed
	}
	if t.Tunnel || !t.DirectLink || osNeedsGzipChunks(t.OSVersion) || (stalledRecently != nil && stalledRecently(t.StallKey())) {
		return gzipConfig
	}
	return uncompressed
}

// osNeedsGzipChunks reports whether OSVersion is a WendyOS older than
// firstUncompressedChunkOSVersion, or unknown. Dev builds and non-WendyOS
// version strings (a distro's "24.04") compare as new enough.
func osNeedsGzipChunks(OSVersion string) bool {
	v := strings.TrimPrefix(strings.TrimSpace(OSVersion), "WendyOS-")
	if v == "" {
		return true
	}
	if version.IsDev(v) {
		return false
	}
	return version.CompareVersions(v, firstUncompressedChunkOSVersion) < 0
}

// StallStore remembers devices that needed gzip fallback. The zero value uses the user cache.
type StallStore string

// Path returns the stall history file for this store.
func (store StallStore) Path() (string, error) {
	dir := string(store)
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(base, "wendy")
	}
	return filepath.Join(dir, "chunk-upload-stalls.json"), nil
}

// Load returns the recorded stalls by key. A missing, unreadable
// or corrupt file reads as no stalls: the memory must never fail a deploy.
func (store StallStore) Load() map[string]time.Time {
	stalls := map[string]time.Time{}
	p, err := store.Path()
	if err != nil {
		return stalls
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return stalls
	}
	if err := json.Unmarshal(data, &stalls); err != nil {
		return map[string]time.Time{}
	}
	return stalls
}

// Recently reports whether key's device stalled uncompressed
// within StallMemory of now.
func (store StallStore) Recently(key string, now time.Time) bool {
	if key == "" {
		return false
	}
	at, ok := store.Load()[key]
	return ok && now.Sub(at) < StallMemory
}

// Remember records that key's device stalled uncompressed at
// now, and drops entries older than StallMemory. It replaces the file
// atomically, serializing writers with a lock file to prevent concurrent
// read-modify-write races. Callers treat an error as best effort.
func (store StallStore) Remember(key string, now time.Time) error {
	if key == "" {
		return nil
	}
	p, err := store.Path()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}

	// Serialize writers with a lock file to prevent concurrent
	// read-modify-write races from losing updates. Opened read-only (rather
	// than O_RDWR) and created 0644 rather than 0600: under `sudo wendy run`
	// this file (and the data file below) would otherwise become root-owned,
	// silently breaking the user's own later, unprivileged runs (M5). flock(2)
	// locks a whole file regardless of the descriptor's read/write mode on
	// darwin and linux (unlike fcntl(2) record locks, which do care) — verified
	// directly against this package's TryLock/Unlock on darwin; linux shares
	// the same flock(2) semantics and is exercised by this package's own
	// GOOS=linux build gate.
	lockPath := p + ".lock"
	f, err := os.OpenFile(lockPath, os.O_RDONLY|os.O_CREATE, 0o644)
	if err != nil {
		return fmt.Errorf("opening stall lock: %w", err)
	}
	defer f.Close()
	// OpenFile's mode is subject to the process umask, and a pre-existing
	// lock file from before this fix could still be 0600; Chmod makes the
	// 0644 exact. Best effort: a foreign-owned lock file this process can
	// already read (that's how it got this far) but not chmod is left as is,
	// which is no worse than before this fix.
	_ = f.Chmod(0o644)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	locked, err := flock.TryLock(f)
	if err != nil {
		return fmt.Errorf("acquiring stall lock: %w", err)
	}
	if !locked {
		if err := cloudaccess.BlockLockFile(ctx, f); err != nil {
			return fmt.Errorf("acquiring stall lock: %w", err)
		}
	}
	defer flock.Unlock(f)

	// Hold the lock across the entire read → prune → write → rename sequence.
	stalls := store.Load()
	for k, at := range stalls {
		if now.Sub(at) >= StallMemory {
			delete(stalls, k)
		}
	}
	stalls[key] = now
	data, err := json.Marshal(stalls)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), "chunk-upload-stalls-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	// os.CreateTemp creates the file 0600; match the 0644 of the lock file
	// and sibling cache files, so a run under sudo doesn't leave a
	// root-only-readable file blocking the user's later, unprivileged runs.
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}
