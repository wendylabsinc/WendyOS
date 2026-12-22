package commands

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/chunkupload"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectpush"
)

const (
	chunkCompressionEnv  = projectpush.CompressionEnv
	chunkStallTimeout    = projectpush.StallTimeout
	chunkStallMemory     = projectpush.StallMemory
	chunkStallMemoryDays = projectpush.StallMemoryDays
)

// chunkUploadConfig is how one chunk push sends its WriteChunks messages.
type chunkUploadConfig struct {
	compressor   string        // chunkupload.Gzip, or "" for uncompressed
	stallTimeout time.Duration // > 0 runs the stall watchdog; set only when uncompressed
	stallKey     string        // the device's stall-memory key; "" records nothing
}

// gzipChunkUploadConfig is gzip with no watchdog: PR 1's transport, used over
// cloud tunnels, for old or unknown WendyOS, after a stall, and by callers
// that do not know their device.
var gzipChunkUploadConfig = chunkUploadConfig{compressor: chunkupload.Gzip}

func (c chunkUploadConfig) shared() projectpush.Config {
	return projectpush.Config{Compressor: c.compressor, StallTimeout: c.stallTimeout, StallKey: c.stallKey}
}
func localUploadConfig(c projectpush.Config) chunkUploadConfig {
	return chunkUploadConfig{compressor: c.Compressor, stallTimeout: c.StallTimeout, stallKey: c.StallKey}
}
func (c chunkUploadConfig) describe() string { return c.shared().Describe() }

// chunkUploadTarget is what the compression policy knows about a push.
type chunkUploadTarget struct {
	tunnel    bool   // a cloud tunnel: bandwidth-bound, so gzip pays for itself
	osVersion string // the agent's os_version, "" when unknown
	deviceKey string // deviceFingerprintKey, "" when unknown
	// directLink is true only when the device is reached at a link-local
	// address (USB-C NCM, or a direct cable with no DHCP server). Uncompressed
	// was measured about 15% faster than gzip there (WDY-3211, Orin Nano over
	// USB-C at 347 MB/s). A routable LAN or Wi-Fi hop has no matching
	// measurement — a compressible layer could go 2-3x slower uncompressed —
	// so auto keeps gzip there until the hardware matrix covers it.
	directLink bool
}

func chooseChunkUploadConfig(mode string, t chunkUploadTarget, stalledRecently func(string) bool) chunkUploadConfig {
	return localUploadConfig(projectpush.ChooseConfig(mode, projectpush.Target{Tunnel: t.tunnel, OSVersion: t.osVersion, DeviceKey: t.deviceKey, DirectLink: t.directLink}, stalledRecently))
}

// warnUnknownChunkCompressionOnce guards the unrecognized-WENDY_CHUNK_COMPRESSION
// warning so a long-lived process (or a loop of deploys in one `wendy`
// invocation) prints it once, not on every push. It is a *sync.Once, rather
// than a plain sync.Once, purely so tests can reset it between cases.
var warnUnknownChunkCompressionOnce = &sync.Once{}

// chunkCompressionModeFromEnv reads WENDY_CHUNK_COMPRESSION for
// chunkUploadConfigFor. An unrecognized value (anything but ""/auto/gzip/none,
// case- and space-insensitive — chooseChunkUploadConfig's own normalization)
// is most often a typo, and typo'd env vars are usually silent; warn about it
// once via cliNotice, naming the valid values, then fall back to auto exactly
// as chooseChunkUploadConfig already would. The validation lives here rather
// than in chooseChunkUploadConfig so that function stays a pure mapping from
// (already read) inputs to a config, with no I/O of its own.
func chunkCompressionModeFromEnv() string {
	mode := os.Getenv(chunkCompressionEnv)
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "auto", "gzip", "none":
	default:
		warnUnknownChunkCompressionOnce.Do(func() {
			cliNotice("%s=%q is not one of auto, gzip or none; using auto.", chunkCompressionEnv, mode)
		})
	}
	return mode
}

// chunkUploadConfigFor resolves the config for a push over conn. A failed
// version probe leaves the OS version unknown, which picks gzip.
//
// For non-tunnel connections, directLink comes from isLinkLocalIP(registryIPResolver(conn.Host)) —
// the same pair docker.go's Apple Container registry path already uses to tell a
// direct device hop from a routed one. For cloud tunnels (conn.Reconnect != nil),
// conn.Host is the device's display name (e.g. "Ethan Nano"), not an address; the
// lookup is skipped entirely because it would be doomed and the tunnel picks gzip
// regardless, so directLink stays false.
//
// conn.Addr is not a cheaper substitute for directLink's computation:
// it is set (grpcclient/client.go) to the exact dial string the caller
// passed in, i.e. conn.Host plus a port, never a separately resolved IP, so
// there is no second, already-resolved address to prefer over Host.
// registryIPResolver itself costs no network round trip for the common direct
// case: a USB-C NCM or bare-cable device's Host is already a link-local IP
// literal, which netip.ParseAddr matches before any DNS lookup is attempted;
// only a hostname target pays for the lookup registryIPResolver already makes
// on that path today.
//
// Session-broker connections (conn.IsSessionProxy) need no special case:
// ConnectSessionProxy sets Host to the broker's Spec.Host — the verified
// device's own host, not the broker's loopback socket — so the same rule
// applies unchanged. If that were ever loopback instead, isLinkLocalIP would
// correctly report false (loopback is not link-local), falling back to gzip
// exactly as the ruling requires for an unidentifiable device.
func chunkUploadConfigFor(ctx context.Context, conn *grpcclient.AgentConnection) chunkUploadConfig {
	isTunnel := conn.Reconnect != nil
	// For a tunnel, conn.Host is the device's display name (e.g. "Ethan Nano"),
	// not an address; resolveRegistryIP would run a doomed DNS lookup and mDNS
	// browse (~200 ms) with no outcome change, since a tunnel picks gzip
	// regardless. Skip it entirely for cloud tunnels.
	var directLink bool
	if !isTunnel {
		directLink = imagebuild.IsLinkLocalIP(registryIPResolver(conn.Host))
	}
	t := chunkUploadTarget{
		tunnel:     isTunnel,
		directLink: directLink,
	}
	if v, err := agentVersionForRun(ctx, conn); err == nil {
		t.osVersion, t.deviceKey = v.GetOsVersion(), deviceFingerprintKey(v)
	}
	now := time.Now()
	return chooseChunkUploadConfig(chunkCompressionModeFromEnv(), t, func(key string) bool {
		return chunkUploadStalledRecently(key, now)
	})
}

// registryIPResolver is the function used to resolve a registry host to an IP.
// Tests swap it to observe/control resolution behavior. It defaults to
// resolveRegistryIP.
var registryIPResolver = cliBuilder.ResolveRegistryIP

// chunkStallTestDir, when non-empty, overrides the stall memory's directory.
var chunkStallTestDir string

func chunkStallPath() (string, error)       { return projectpush.StallStore(chunkStallTestDir).Path() }
func loadChunkStalls() map[string]time.Time { return projectpush.StallStore(chunkStallTestDir).Load() }
func chunkUploadStalledRecently(key string, now time.Time) bool {
	return projectpush.StallStore(chunkStallTestDir).Recently(key, now)
}
func rememberChunkUploadStall(key string, now time.Time) error {
	return projectpush.StallStore(chunkStallTestDir).Remember(key, now)
}
