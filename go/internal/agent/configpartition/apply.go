package configpartition

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/sysextfs"
	"github.com/wendylabsinc/wendy/go/internal/agent/trustedkeys"
	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/agent/network"
	"github.com/wendylabsinc/wendy/go/internal/agent/networkaccess"
	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"github.com/wendylabsinc/wendy/go/internal/shared/atomicfile"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/wendyconf"
	"github.com/wendylabsinc/wendy/go/internal/supervisor"
)

// elfMachineByArch maps GOARCH values to ELF e_machine field values (little-endian uint16).
var elfMachineByArch = map[string]uint16{
	"arm64": 0x00B7, // EM_AARCH64
	"amd64": 0x003E, // EM_X86_64
}

const (
	configDir          = "/config"
	agentBinaryName    = "wendy-agent"
	defaultInstallPath = "/opt/wendyos/bin/wendy-agent"
)

// localAgentMarker says the binary is a --binary build, which the user chose
// over the image's agent.
const localAgentMarker = "wendy-agent.local"

// validateELF checks that the file at path is a 64-bit ELF binary compiled for
// the same architecture as the running process.
func validateELF(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	// Read the first 20 bytes: ELF ident (16 bytes) + e_type (2) + e_machine (2).
	buf := make([]byte, 20)
	if _, err := io.ReadFull(f, buf); err != nil {
		return fmt.Errorf("reading ELF header: %w", err)
	}

	// Magic: \x7fELF
	if buf[0] != 0x7f || buf[1] != 'E' || buf[2] != 'L' || buf[3] != 'F' {
		return fmt.Errorf("not an ELF binary (bad magic)")
	}

	// EI_CLASS == 2 → 64-bit
	if buf[4] != 2 {
		return fmt.Errorf("not a 64-bit ELF (EI_CLASS=%d)", buf[4])
	}

	// EI_DATA == 1 → little-endian (required — e_machine is decoded as little-endian below)
	if buf[5] != 1 {
		return fmt.Errorf("not a little-endian ELF (EI_DATA=%d)", buf[5])
	}

	// e_machine at bytes 18–19, little-endian
	machine := uint16(buf[18]) | uint16(buf[19])<<8
	expected, ok := elfMachineByArch[runtime.GOARCH]
	if !ok {
		return fmt.Errorf("unsupported host architecture: %s", runtime.GOARCH)
	}
	if machine != expected {
		return fmt.Errorf("ELF architecture mismatch: file=0x%04X want=0x%04X (%s)", machine, expected, runtime.GOARCH)
	}

	return nil
}

// parseINI parses a minimal INI file into map[section]map[key]value.
// Lines starting with '#' or ';' are comments. Keys and values are trimmed.
// Duplicate keys in the same section take the last value.
func parseINI(data []byte) map[string]map[string]string {
	result := make(map[string]map[string]string)
	var section string
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line[1 : len(line)-1]
			if result[section] == nil {
				result[section] = make(map[string]string)
			}
			continue
		}
		if section == "" {
			continue
		}
		if idx := strings.IndexByte(line, '='); idx > 0 {
			key := strings.TrimSpace(line[:idx])
			val := strings.TrimSpace(line[idx+1:])
			result[section][key] = val
		}
	}
	return result
}

// copyFile copies src to dst with the given permissions, flushing before returning.
func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}

	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst) //nolint:errcheck
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(dst) //nolint:errcheck
		return err
	}
	return out.Close()
}

func applyBinaryUpdate(logger *zap.Logger, cfgDir, installPath string) bool {
	src := cfgDir + "/" + agentBinaryName
	if _, err := os.Stat(src); os.IsNotExist(err) {
		// An older agent that installed the seed left its marker behind.
		os.Remove(filepath.Join(cfgDir, localAgentMarker)) //nolint:errcheck
		return false
	}

	if err := validateELF(src); err != nil {
		logger.Error("Config partition binary failed ELF validation, removing",
			zap.String("path", src), zap.Error(err))
		os.Remove(src) //nolint:errcheck
		return false
	}

	// A seeded binary written under a merged sysext hierarchy is discarded on the
	// next boot, so the seed would silently do nothing and retry forever.
	if err := sysextfs.CheckDurable(filepath.Dir(installPath)); err != nil {
		logger.Error("Refusing to install agent binary from config partition",
			zap.String("dst", installPath), zap.Error(err))
		return false
	}

	tmp := installPath + ".new"
	if err := copyFile(src, tmp, 0o755); err != nil {
		logger.Error("Failed to copy agent binary from config partition",
			zap.String("src", src), zap.String("dst", tmp), zap.Error(err))
		return false
	}

	if err := os.Rename(tmp, installPath); err != nil {
		logger.Error("Failed to install agent binary (rename)",
			zap.String("tmp", tmp), zap.String("dst", installPath), zap.Error(err))
		os.Remove(tmp) //nolint:errcheck
		return false
	}

	if err := os.Remove(src); err != nil {
		logger.Warn("Failed to remove config partition binary after install",
			zap.String("path", src), zap.Error(err))
	}
	os.Remove(filepath.Join(cfgDir, localAgentMarker)) //nolint:errcheck

	logger.Info("Installed agent binary from config partition, signalling restart",
		zap.String("installPath", installPath))
	return true
}

// enrollmentPending means the image agent can still redeem the baked ACME
// credential. It lives on /config, outside the trial snapshot, so a seed that
// enrolled and was then rejected would lose it.
func enrollmentPending(cfgDir, configPath string) bool {
	if _, err := os.Stat(filepath.Join(cfgDir, "acme-enrollment.json")); err != nil {
		return false
	}
	for _, f := range []string{"acme-first-boot-attempt.json", "provisioning.json", "enrollment.json"} {
		if _, err := os.Stat(filepath.Join(configPath, f)); err == nil {
			return false
		}
	}
	return true
}

func seedWaiting(cfgDir, configPath string) bool {
	if _, ok := supervisor.InboxFromEnv(); !ok {
		return false
	}
	if _, err := os.Stat(filepath.Join(cfgDir, agentBinaryName)); err != nil {
		return false
	}
	return !enrollmentPending(cfgDir, configPath)
}

// EnrollmentPending and SeedWaiting let the agent restart once after
// first-boot enrollment, so the seed it held back is staged at once.
func EnrollmentPending(configPath string) bool { return enrollmentPending(configDir, configPath) }
func SeedWaiting(configPath string) bool       { return seedWaiting(configDir, configPath) }

// supervisorStatusPath is a variable so tests can point it elsewhere.
var supervisorStatusPath = supervisor.StatusPath

// stageSeedForSupervisor hands the seed to the agent supervisor, which runs
// it as a trial; installing it over the running binary would skip every check.
func stageSeedForSupervisor(logger *zap.Logger, cfgDir, inbox, configPath string) bool {
	src, marker := filepath.Join(cfgDir, agentBinaryName), filepath.Join(cfgDir, localAgentMarker)
	if _, err := os.Stat(src); os.IsNotExist(err) {
		os.Remove(marker) //nolint:errcheck
		return false
	}
	_, err := os.Stat(marker)
	local := err == nil
	if reason := supervisor.PausedReason(supervisorStatusPath); reason != "" {
		logger.Info("Keeping the config partition agent binary until updates resume", zap.String("reason", reason))
		return false
	}
	if st, err := supervisor.ReadStatus(supervisorStatusPath); err == nil && st.Role != "" && st.Role != supervisor.RoleImage {
		// An agent was chosen on /data since; the seed must not replace it.
		logger.Info("Dropping the config partition agent binary: an agent from /data is running")
		os.Remove(src)    //nolint:errcheck
		os.Remove(marker) //nolint:errcheck
		return false
	}
	if enrollmentPending(cfgDir, configPath) {
		logger.Info("Keeping the config partition agent binary until first-boot enrollment is done")
		return false
	}
	if _, err := os.Stat(filepath.Join(cfgDir, "wendy.conf")); err == nil {
		// Wi-Fi added during the seed's trial is not in its snapshot, so
		// rejecting the seed would delete it.
		logger.Info("Keeping the config partition agent binary until wendy.conf is applied")
		return false
	}
	if err := validateELF(src); err != nil {
		logger.Error("Config partition binary failed ELF validation, removing", zap.String("path", src), zap.Error(err))
		os.Remove(src)    //nolint:errcheck
		os.Remove(marker) //nolint:errcheck
		return false
	}
	data, err := os.ReadFile(src)
	if err != nil {
		logger.Error("Failed to read agent binary from config partition", zap.Error(err))
		return false
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	staged := filepath.Join(inbox, sha)
	if err := copyFile(src, staged, 0o755); err != nil {
		logger.Error("Failed to stage agent binary from config partition", zap.Error(err))
		return false
	}
	// A --binary always gets its trial; a downloaded seed only when it is newer.
	if err := supervisor.WriteIncoming(inbox, supervisor.Incoming{SHA256: sha, Seed: !local}); err != nil {
		logger.Error("Failed to stage agent binary from config partition", zap.Error(err))
		os.Remove(staged) //nolint:errcheck
		return false
	}
	if err := os.Remove(src); err != nil {
		// Left on /config it is staged again on every start: restarting for it
		// would loop. The supervisor takes it at the agent's next restart.
		logger.Error("Staged the config partition agent binary but cannot remove it", zap.Error(err))
		return false
	}
	os.Remove(marker) //nolint:errcheck
	logger.Info("Staged agent binary from config partition for the supervisor", zap.String("sha256", sha), zap.Bool("local", local))
	return true
}

// Seams so applyWendyConf runs in tests without NetworkManager or /etc.
var (
	addProfileFn      = network.AddOrUpdateProfile
	activateProfileFn = network.ActivateProfile
	applyDeviceNameFn = applyDeviceName
	sleepFn           = time.Sleep
)

const (
	// wendyConfAttemptsFile lives in the agent config dir: a counter on /config
	// would be lost with the file it counts.
	wendyConfAttemptsFile = "wendy-conf-attempts"
	maxWendyConfAttempts  = 5
	// nmWaitBudget bounds the wait for NetworkManager across the whole file:
	// Apply runs before the agent serves anything.
	nmWaitBudget = 20 * time.Second
	nmMaxBackoff = 5 * time.Second
)

// errInvalidDeviceName marks a name that no retry can apply.
var errInvalidDeviceName = errors.New("invalid device name")

// applyWendyConf applies the Wi-Fi networks and device name in wendy.conf. What
// was rejected is dropped; what failed only because NetworkManager or /etc was
// not ready is kept for a later boot.
func applyWendyConf(logger *zap.Logger, cfgDir, configPath string) {
	confPath := filepath.Join(cfgDir, "wendy.conf")
	data, err := os.ReadFile(confPath)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		logger.Error("Failed to read wendy.conf from config partition",
			zap.String("path", confPath), zap.Error(err))
		retainWendyConf(logger, confPath, configPath, nil, nil)
		return
	}

	sections := parseINI(data)
	creds := wendyconf.UnmarshalWiFi(sections)
	var keptCreds []wendyconf.WifiCredential
	if len(creds) == 0 {
		logger.Warn("wendy.conf has no usable WiFi credentials, skipping WiFi provisioning")
	} else {
		ctx := context.Background()
		var waited time.Duration
		for _, c := range creds {
			err := addProfileWaitingForNM(ctx, c, &waited)
			switch {
			case err == nil:
				logger.Info("Registered WiFi profile from config partition",
					zap.String("ssid", c.SSID),
					zap.Int32("priority", c.Priority))
			case network.NetworkManagerUnavailable(err):
				logger.Warn("NetworkManager is unavailable, keeping WiFi profile for the next boot",
					zap.String("ssid", c.SSID), zap.Error(err))
				keptCreds = append(keptCreds, c)
			default:
				logger.Error("Failed to register WiFi profile from config partition",
					zap.String("ssid", c.SSID), zap.Error(err))
			}
		}
		// Try to bring up the first (highest-priority) credential so the
		// device is online immediately when it's in range. Lower-priority
		// profiles stay saved for future locations.
		for _, c := range creds {
			if err := activateProfileFn(ctx, c.SSID); err != nil {
				logger.Warn("Could not activate WiFi profile",
					zap.String("ssid", c.SSID), zap.Error(err))
				continue
			}
			logger.Info("Activated WiFi profile from config partition", zap.String("ssid", c.SSID))
			break
		}
	}

	var keptName string
	if name := sections["device"]["name"]; name != "" {
		if err := applyDeviceNameFn(logger, name); err != nil {
			logger.Error("Failed to apply device name from config partition",
				zap.String("name", name), zap.Error(err))
			if !errors.Is(err, errInvalidDeviceName) {
				keptName = name
			}
		}
	}

	if len(keptCreds) == 0 && keptName == "" {
		removeWendyConf(logger, confPath, configPath)
		return
	}
	retainWendyConf(logger, confPath, configPath, data, marshalWendyConf(keptCreds, keptName))
}

// addProfileWaitingForNM registers c, retrying while NetworkManager is
// unavailable and the budget shared by the whole file (*waited) lasts.
func addProfileWaitingForNM(ctx context.Context, c wendyconf.WifiCredential, waited *time.Duration) error {
	cred := network.SavedCredential{
		SSID:     c.SSID,
		Password: c.Password,
		Priority: c.Priority,
		Hidden:   c.Hidden,
		Security: c.Security,
	}
	for delay := time.Second; ; delay = min(2*delay, nmMaxBackoff) {
		err := addProfileFn(ctx, cred)
		// A missing nmcli will not appear within the budget; a later boot may still have it.
		if err == nil || !network.NetworkManagerUnavailable(err) || errors.Is(err, network.ErrNMCLINotFound) ||
			*waited+delay > nmWaitBudget {
			return err
		}
		sleepFn(delay)
		*waited += delay
	}
}

// marshalWendyConf renders wendy.conf the way the CLI writes it.
func marshalWendyConf(creds []wendyconf.WifiCredential, name string) []byte {
	conf := wendyconf.Marshal(creds)
	if name != "" {
		if len(conf) > 0 {
			conf = append(conf, '\n')
		}
		conf = append(conf, "[device]\nname = "+name+"\n"...)
	}
	return conf
}

// retainWendyConf leaves rest in wendy.conf for the next boot and counts the
// attempt; data and rest are nil when the file could not be read.
func retainWendyConf(logger *zap.Logger, confPath, configPath string, data, rest []byte) {
	// The counter carries the hash of the file it counts, so one left behind by
	// an earlier install does not shorten a new install's retries.
	previous, sum := readWendyConfAttempts(configPath)
	if data != nil && sum != wendyConfSum(data) {
		previous = 0
	}
	attempts := previous + 1
	if attempts >= maxWendyConfAttempts {
		logger.Error("Giving up on wendy.conf after repeated boots could not apply it",
			zap.String("path", confPath), zap.Int("attempts", attempts))
		removeWendyConf(logger, confPath, configPath)
		return
	}

	if data != nil {
		sum = wendyConfSum(data)
		if err := replaceWendyConf(confPath, rest); err != nil {
			logger.Warn("Could not rewrite wendy.conf; keeping it whole for the next boot",
				zap.String("path", confPath), zap.Error(err))
		} else {
			sum = wendyConfSum(rest)
		}
	}
	if err := writeWendyConfAttempts(configPath, attempts, sum); err != nil {
		// An attempt that cannot be counted could repeat on every boot.
		logger.Error("Could not record the wendy.conf attempt, dropping wendy.conf",
			zap.String("configPath", configPath), zap.Error(err))
		removeWendyConf(logger, confPath, configPath)
		return
	}
	logger.Warn("Kept the parts of wendy.conf that could not be applied for the next boot",
		zap.String("path", confPath), zap.Int("attempt", attempts), zap.Int("maxAttempts", maxWendyConfAttempts))
}

// removeWendyConf deletes wendy.conf and its attempt counter; the counter goes
// first so a crash in between re-applies the file instead of skipping it.
func removeWendyConf(logger *zap.Logger, confPath, configPath string) {
	counter := filepath.Join(configPath, wendyConfAttemptsFile)
	if err := os.Remove(counter); err != nil && !os.IsNotExist(err) {
		logger.Warn("Failed to remove the wendy.conf attempt counter",
			zap.String("path", counter), zap.Error(err))
	}
	os.Remove(confPath + ".new") //nolint:errcheck
	if err := os.Remove(confPath); err != nil && !os.IsNotExist(err) {
		logger.Warn("Failed to remove wendy.conf after applying",
			zap.String("path", confPath), zap.Error(err))
	}
}

// readWendyConfAttempts returns the stored attempt count and the hash of the
// wendy.conf it counts; a missing or malformed counter reads as zero.
func readWendyConfAttempts(configPath string) (int, string) {
	raw, err := os.ReadFile(filepath.Join(configPath, wendyConfAttemptsFile))
	if err != nil {
		return 0, ""
	}
	fields := strings.Fields(string(raw))
	if len(fields) != 2 {
		return 0, ""
	}
	n, err := strconv.Atoi(fields[0])
	if err != nil || n < 0 {
		return 0, ""
	}
	return n, fields[1]
}

func writeWendyConfAttempts(configPath string, attempts int, sum string) error {
	if sum == "" {
		sum = "-"
	}
	if err := os.MkdirAll(configPath, 0o700); err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(configPath, wendyConfAttemptsFile),
		[]byte(fmt.Sprintf("%d %s\n", attempts, sum)), 0o600)
}

func wendyConfSum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// replaceWendyConf swaps in the new content by rename, so a power cut leaves
// either the old file or the new one. No chmod: /config may be FAT.
func replaceWendyConf(confPath string, data []byte) error {
	tmp := confPath + ".new"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, confPath)
	}
	if err != nil {
		os.Remove(tmp) //nolint:errcheck
		return err
	}
	if d, err := os.Open(filepath.Dir(confPath)); err == nil {
		d.Sync()  //nolint:errcheck
		d.Close() //nolint:errcheck
	}
	return nil
}

// maxDeviceNameLen caps the device name so the hostname this package derives as
// "wendyos-<name>" (via generate-hostname.sh in applyDeviceName) stays within the
// 63-octet RFC 1035 label limit. The 8-character "wendyos-" prefix leaves 55
// characters for the name; longer names produce an invalid hostname label.
const maxDeviceNameLen = 55

// validDeviceName: letter-led, 3-55 chars of [a-z0-9-], no trailing hyphen so the
// derived "wendyos-<name>" stays a valid DNS label. Mirrors is_valid_device_name.
func validDeviceName(name string) bool {
	if len(name) < 3 || len(name) > maxDeviceNameLen {
		return false
	}
	for i, c := range name {
		switch {
		case c >= 'a' && c <= 'z':
			// always ok
		case (c >= '0' && c <= '9') || c == '-':
			if i == 0 {
				return false // must start with a letter
			}
		default:
			return false
		}
	}
	return name[len(name)-1] != '-'
}

func persistDeviceName(logger *zap.Logger, root, name string) error {
	if !validDeviceName(name) {
		return fmt.Errorf("%w %q: must match ^[a-z][a-z0-9-]{1,53}[a-z0-9]$", errInvalidDeviceName, name)
	}

	deviceNamePath := filepath.Join(root, "etc/wendyos/device-name")
	// Remember the stored name so a rename that fails below can put it back.
	previous, err := os.ReadFile(deviceNamePath)
	hadPrevious := err == nil
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("reading previous device name: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(deviceNamePath), 0o755); err != nil {
		return fmt.Errorf("creating /etc/wendyos: %w", err)
	}
	if err := os.WriteFile(deviceNamePath, []byte(name+"\n"), 0o644); err != nil {
		return fmt.Errorf("writing device name: %w", err)
	}
	logger.Info("Wrote device name", zap.String("name", name), zap.String("path", deviceNamePath))

	// A device-name apply is a deliberate re-identification, so clear any explicit
	// rename — it outranks device-name (hostname.go, update-mdns-uuid.sh) and would
	// otherwise override this name on the next boot.
	explicitHostnamePath := filepath.Join(root, "etc/wendy-agent/hostname")
	if err := os.Remove(explicitHostnamePath); err == nil {
		logger.Info("Cleared explicit hostname so the device name takes effect",
			zap.String("path", explicitHostnamePath))
	} else if !os.IsNotExist(err) {
		logger.Warn("Could not clear explicit hostname; it will keep overriding the device name",
			zap.String("path", explicitHostnamePath), zap.Error(err))
		// Do not publish the new device name while hostname generation still
		// selects the old explicit value. A retry can finish once it is removable.
		err = fmt.Errorf("clearing explicit hostname before applying device name: %w", err)
		// Nor leave it stored, where it would take effect unannounced whenever
		// the explicit hostname is next cleared.
		var restoreErr error
		if hadPrevious {
			restoreErr = os.WriteFile(deviceNamePath, previous, 0o644)
		} else {
			restoreErr = os.Remove(deviceNamePath)
		}
		if restoreErr != nil {
			restoreErr = fmt.Errorf("restoring previous device name: %w", restoreErr)
		}
		return errors.Join(err, restoreErr)
	}

	return nil
}

func applyDeviceName(logger *zap.Logger, name string) error {
	if err := persistDeviceName(logger, "/", name); err != nil {
		return err
	}

	// Build an env with a full system PATH so scripts can find standard
	// utilities (mkdir, logger, etc.) even when the agent runs under systemd
	// with a restricted PATH.
	env := os.Environ()
	const systemPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	replaced := false
	for i, e := range env {
		if strings.HasPrefix(e, "PATH=") {
			env[i] = "PATH=" + systemPath
			replaced = true
			break
		}
	}
	if !replaced {
		env = append(env, "PATH="+systemPath)
	}

	// generate-hostname.sh reads /etc/wendyos/device-name (which we just wrote)
	// and derives wendyos-<name>, updating /etc/hostname and the running hostname.
	hostnameScript := exec.Command("/usr/sbin/generate-hostname.sh")
	hostnameScript.Env = env
	if out, err := hostnameScript.CombinedOutput(); err != nil {
		logger.Warn("generate-hostname.sh failed", zap.Error(err), zap.String("output", string(out)))
	} else {
		logger.Info("Hostname updated", zap.String("hostname", "wendyos-"+name))
	}

	// update-mdns-uuid.sh runs at boot, before the agent, so it cannot publish a
	// name applied here at runtime. Update the avahi service file directly
	// instead. (It is no longer the one-shot placeholder replacer it once was —
	// it now re-derives name/displayname from device-name on every boot, which is
	// why services.ReassertHostnameAdvertisement re-applies an explicit rename
	// over the top of it at startup.)
	updateAvahiDeviceName(logger, name, env)

	return nil
}

// restartAvahiDaemon restarts avahi-daemon so it re-reads the service files.
//
// --reload (SIGHUP) only refreshes service files; it does not re-read the
// hostname from gethostname(), so %h would stay stale. A full restart picks up
// both the new service file and the updated hostname.
//
// Use the absolute path: exec.Command resolves binaries from the calling
// process's PATH, not from cmd.Env, so bare "systemctl" would not be found.
func restartAvahiDaemon(logger *zap.Logger, env []string) bool {
	// Discovery is best-effort: a stuck service manager must not keep the
	// setup listener from serving or prevent enrollment from completing.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	restart := exec.CommandContext(ctx, "/usr/bin/systemctl", "restart", "avahi-daemon")
	restart.Env = env
	// Bound output-pipe cleanup too, in case a child inherits systemctl's
	// stdout/stderr and survives cancellation of the command itself.
	restart.WaitDelay = time.Second
	if out, err := restart.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		logger.Warn("systemctl restart avahi-daemon failed", zap.Error(err), zap.String("output", string(out)))
		return false
	}
	return true
}

// updateAvahiDeviceName rewrites the name/displayname/fqdn TXT records in the
// avahi service file and reloads avahi-daemon so mDNS picks up the new name.
func updateAvahiDeviceName(logger *zap.Logger, name string, env []string) {
	unlock := services.LockAvahiServiceFile()
	defer unlock()

	const serviceFile = "/etc/avahi/services/wendyos-mdns.service"

	data, err := os.ReadFile(serviceFile)
	if err != nil {
		logger.Warn("Could not read avahi service file", zap.String("path", serviceFile), zap.Error(err))
		return
	}

	displayName := avahiDisplayName(name)
	fqdn := "sh.wendy." + name

	content := replaceTXTRecord(string(data), "name", name)
	content = replaceTXTRecord(content, "displayname", displayName)
	content = replaceTXTRecord(content, "fqdn", fqdn)

	if err := os.WriteFile(serviceFile, []byte(content), 0o644); err != nil {
		logger.Warn("Could not write avahi service file", zap.String("path", serviceFile), zap.Error(err))
		return
	}

	if restartAvahiDaemon(logger, env) {
		logger.Info("Restarted avahi-daemon with new device name", zap.String("name", name))
	}
}

// UpdateAvahiForProvisioning rewrites the _wendyos._udp service block in the
// avahi service file to advertise the mTLS port, a tls=true TXT record, and a
// principal=<SPIFFE device URI> TXT record, then restarts avahi-daemon so the
// mDNS advertisement reflects that the device is now provisioned. The
// principal is what mesh peers dial: it is the full device identity, so a
// sighting cannot be spoofed by re-advertising someone else's id.
func UpdateAvahiForProvisioning(logger *zap.Logger, mtlsPort int, principal string) {
	updateAvahiService(logger, defaultAvahiServiceDir, mtlsPort, true, principal, AccessEnrolled, func() bool {
		return restartAvahiDaemon(logger, nil)
	})
}

// UpdateAvahiForUnprovisioning reverts the _wendyos._udp service block to
// advertise the plaintext agent port, a tls=false TXT record, and removes the
// principal TXT record, then restarts avahi-daemon. It is the inverse of
// UpdateAvahiForProvisioning, used when a device is unprovisioned so it is
// rediscoverable for re-enrollment. access is AccessOpen or AccessClosed.
func UpdateAvahiForUnprovisioning(logger *zap.Logger, plaintextPort int, access string) {
	updateAvahiService(logger, defaultAvahiServiceDir, plaintextPort, false, "", access, func() bool {
		return restartAvahiDaemon(logger, nil)
	})
}

// ApplyDiscoveryAccess hides or restores Wendy's avahi advertisements to match
// the saved network access choice. Best-effort like the other discovery
// updates: local mode binds only loopback anyway, so a read-only or
// locked-down /etc is logged rather than stopping the agent.
func ApplyDiscoveryAccess(logger *zap.Logger, policy networkaccess.Policy) {
	unlock := services.LockAvahiServiceFile()
	defer unlock()

	changed, err := policy.UpdateAdvertisements(defaultAvahiServiceDir)
	if err != nil {
		logger.Warn("Could not apply discovery access choice", zap.Error(err))
	}
	if changed {
		restartAvahiDaemon(logger, nil)
	}
}

// The access TXT record values: the device's access shape.
const (
	AccessOpen     = "open"
	AccessClosed   = "closed"
	AccessEnrolled = "enrolled"
)

// defaultAvahiServiceDir is the directory scanned for avahi service files on
// a real device. Tests pass an alternate directory to updateAvahiService.
const defaultAvahiServiceDir = "/etc/avahi/services"

// updateAvahiService points the _wendyos._udp advertisement at the given port
// and sets its tls and principal TXT records. The service file name varies by
// image (e.g. wendyos-mdns.service or wendy-agent.service), so we scan all
// files in serviceDir and update the first one that contains a _wendyos._udp
// block.
//
// The avahi restart is injected, like the equivalent helpers in
// internal/agent/services: a test drives this with a real service file in a
// temporary directory, so every guard passes and the restart is reached for
// real. Left un-injected it prompts for polkit authorization on a developer
// machine and blocks the package's tests for the length of that timeout.
func updateAvahiService(logger *zap.Logger, serviceDir string, port int, tls bool, principal, access string, restartAvahi func() bool) {
	unlock := services.LockAvahiServiceFile()
	defer unlock()

	entries, err := os.ReadDir(serviceDir)
	if err != nil {
		logger.Warn("Could not read avahi services dir", zap.String("path", serviceDir), zap.Error(err))
		return
	}

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".service") {
			continue
		}
		serviceFile := filepath.Join(serviceDir, e.Name())
		data, err := os.ReadFile(serviceFile)
		if err != nil {
			continue
		}
		if !strings.Contains(string(data), "_wendyos._udp") {
			continue
		}

		content := updateWendyOSServicePort(string(data), port, tls, principal, access)
		if content == string(data) {
			// Runs on every agent start: a needless restart drops the
			// advertisement, and a stop while avahi still probes can abort it.
			return
		}
		if err := os.WriteFile(serviceFile, []byte(content), 0o644); err != nil {
			logger.Warn("Could not write avahi service file",
				zap.String("path", serviceFile), zap.Error(err))
			return
		}

		if restartAvahi() {
			logger.Info("Updated avahi advertisement",
				zap.String("file", e.Name()), zap.Int("port", port), zap.Bool("tls", tls), zap.String("principal", principal))
		}
		return
	}

	logger.Warn("No avahi service file with _wendyos._udp found; mDNS not updated")
}

// updateWendyOSServicePort finds the _wendyos._udp service block and updates
// its port, tls TXT record, and principal TXT record. Other service blocks
// (SSH, HTTP, etc.) are left untouched. When principal is empty, the TXT
// record is removed (used on unprovisioning).
func updateWendyOSServicePort(content string, port int, tls bool, principal, access string) string {
	const typeTag = "<type>_wendyos._udp</type>"
	portRe := regexp.MustCompile(`<port>\d+</port>`)

	typeIdx := strings.Index(content, typeTag)
	if typeIdx < 0 {
		return content
	}

	// Walk back to find the opening <service tag for this block.
	serviceStart := strings.LastIndex(content[:typeIdx], "<service")
	if serviceStart < 0 {
		serviceStart = typeIdx
	}

	// Walk forward to find the closing </service> tag for this block.
	closeOffset := strings.Index(content[typeIdx:], "</service>")
	if closeOffset < 0 {
		return content
	}
	serviceEnd := typeIdx + closeOffset + len("</service>")

	block := content[serviceStart:serviceEnd]

	// Update port only within this block.
	block = portRe.ReplaceAllString(block, fmt.Sprintf("<port>%d</port>", port))

	// Add or update the tls TXT record.
	tlsValue := "false"
	if tls {
		tlsValue = "true"
	}
	if strings.Contains(block, "<txt-record>tls=") {
		block = replaceTXTRecord(block, "tls", tlsValue)
	} else {
		block = strings.Replace(block, "</service>",
			"    <txt-record>tls="+tlsValue+"</txt-record>\n  </service>", 1)
	}

	if principal == "" || !strings.Contains(block, "<txt-record>principal="+principal+"</txt-record>") {
		// Discard the previous enrollment's Cloud name before advertising a
		// new enrollment or returning the device to local discovery.
		block = regexp.MustCompile(`\s*<txt-record>cloud-name=[^<]*</txt-record>`).ReplaceAllString(block, "")
	}
	block = updatePrincipalTXTRecord(block, principal)

	// The access shape, so a client knows what it is talking to before it
	// connects: open, closed (trusted keys only) or enrolled.
	if strings.Contains(block, "<txt-record>access=") {
		block = replaceTXTRecord(block, "access", access)
	} else {
		block = strings.Replace(block, "</service>",
			"    <txt-record>access="+access+"</txt-record>\n  </service>", 1)
	}

	return content[:serviceStart] + block + content[serviceEnd:]
}

// updatePrincipalTXTRecord adds, updates, or removes the principal TXT record
// within a single _wendyos._udp service block. The record carries the device's
// full SPIFFE principal — the identity mesh peers dial and pin TLS against.
// An empty principal removes the record (used on unprovisioning, where no
// identity is held).
func updatePrincipalTXTRecord(block string, principal string) string {
	block = regexp.MustCompile(`\s*<txt-record>(orgid|assetid)=[^<]*</txt-record>`).ReplaceAllString(block, "")
	principalRe := regexp.MustCompile(`\s*<txt-record>principal=[^<]*</txt-record>`)
	hasRecord := strings.Contains(block, "<txt-record>principal=")

	if principal == "" {
		if hasRecord {
			block = principalRe.ReplaceAllString(block, "")
		}
		return block
	}

	if hasRecord {
		return replaceTXTRecord(block, "principal", principal)
	}
	return strings.Replace(block, "</service>",
		"    <txt-record>principal="+principal+"</txt-record>\n  </service>", 1)
}

// UpdateAvahiSensorlink adds or removes the sensorlink=true TXT record on the
// _wendyos._udp service block and restarts avahi-daemon, so a sensor-source
// device can advertise itself for the `wendy device pair` picker (Task 10)
// independently of provisioning state. Consumer devices in this plan never
// call it; it exists so the source-role wiring and the picker agree on the key.
func UpdateAvahiSensorlink(logger *zap.Logger, on bool) {
	unlock := services.LockAvahiServiceFile()
	defer unlock()

	entries, err := os.ReadDir(defaultAvahiServiceDir)
	if err != nil {
		logger.Warn("Could not read avahi services dir", zap.String("path", defaultAvahiServiceDir), zap.Error(err))
		return
	}

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".service") {
			continue
		}
		serviceFile := filepath.Join(defaultAvahiServiceDir, e.Name())
		data, err := os.ReadFile(serviceFile)
		if err != nil {
			continue
		}
		if !strings.Contains(string(data), "_wendyos._udp") {
			continue
		}

		content := updateWendyOSServiceSensorlink(string(data), on)
		if err := os.WriteFile(serviceFile, []byte(content), 0o644); err != nil {
			logger.Warn("Could not write avahi service file",
				zap.String("path", serviceFile), zap.Error(err))
			return
		}

		if restartAvahiDaemon(logger, nil) {
			logger.Info("Updated avahi sensorlink advertisement",
				zap.String("file", e.Name()), zap.Bool("sensorlink", on))
		}
		return
	}

	logger.Warn("No avahi service file with _wendyos._udp found; sensorlink not updated")
}

// updateWendyOSServiceSensorlink finds the _wendyos._udp service block and
// updates its sensorlink TXT record. Other service blocks are left untouched.
func updateWendyOSServiceSensorlink(content string, on bool) string {
	const typeTag = "<type>_wendyos._udp</type>"

	typeIdx := strings.Index(content, typeTag)
	if typeIdx < 0 {
		return content
	}

	serviceStart := strings.LastIndex(content[:typeIdx], "<service")
	if serviceStart < 0 {
		serviceStart = typeIdx
	}

	closeOffset := strings.Index(content[typeIdx:], "</service>")
	if closeOffset < 0 {
		return content
	}
	serviceEnd := typeIdx + closeOffset + len("</service>")

	block := updateSensorlinkTXTRecord(content[serviceStart:serviceEnd], on)

	return content[:serviceStart] + block + content[serviceEnd:]
}

// updateSensorlinkTXTRecord adds, updates, or removes the sensorlink TXT
// record within a single _wendyos._udp service block, mirroring
// updateAssetIDTXTRecord. on == false removes the record.
func updateSensorlinkTXTRecord(block string, on bool) string {
	sensorlinkRe := regexp.MustCompile(`\s*<txt-record>sensorlink=[^<]*</txt-record>`)
	hasRecord := strings.Contains(block, "<txt-record>sensorlink=")

	if !on {
		if hasRecord {
			block = sensorlinkRe.ReplaceAllString(block, "")
		}
		return block
	}

	if hasRecord {
		return replaceTXTRecord(block, "sensorlink", "true")
	}
	return strings.Replace(block, "</service>",
		"    <txt-record>sensorlink=true</txt-record>\n  </service>", 1)
}

// replaceTXTRecord replaces the value in a <txt-record>key=...</txt-record> line.
func replaceTXTRecord(content, key, value string) string {
	re := regexp.MustCompile(`(<txt-record>` + regexp.QuoteMeta(key) + `=)[^<]*(</txt-record>)`)
	return re.ReplaceAllString(content, `${1}`+value+`${2}`)
}

// avahiDisplayName converts "brave-dolphin" → "Brave Dolphin".
func avahiDisplayName(name string) string {
	words := strings.Split(name, "-")
	for i, w := range words {
		if len(w) > 0 {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

// preProvisionedState is the provisioning state written by the CLI during imaging.
// JSON tags must match provisioningState in internal/agent/services.
type preProvisionedState struct {
	Enrolled  bool   `json:"enrolled"`
	CloudHost string `json:"cloudHost,omitempty"`
	OrgID     int32  `json:"orgId,omitempty"`
	AssetID   int32  `json:"assetId,omitempty"`
	KeyPEM    string `json:"keyPem,omitempty"`
	CertPEM   string `json:"certPem,omitempty"`
	ChainPEM  string `json:"chainPem,omitempty"`
}

// applyPreProvisioning checks cfgDir for a provisioning.json written by the CLI
// at imaging time. If present and valid, it copies the state to configPath so
// ProvisioningService.loadState() picks it up on first boot, then deletes the source.
func applyPreProvisioning(logger *zap.Logger, cfgDir, configPath string) {
	srcPath := filepath.Join(cfgDir, "provisioning.json")
	data, err := os.ReadFile(srcPath)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		logger.Error("Failed to read pre-provisioning state from config partition",
			zap.String("path", srcPath), zap.Error(err))
		os.Remove(srcPath) //nolint:errcheck
		return
	}

	var state preProvisionedState
	if err := json.Unmarshal(data, &state); err != nil {
		logger.Error("Failed to parse pre-provisioning state, removing",
			zap.String("path", srcPath), zap.Error(err))
		os.Remove(srcPath) //nolint:errcheck
		return
	}

	if !state.Enrolled || state.KeyPEM == "" || state.CertPEM == "" || state.CloudHost == "" {
		logger.Error("Pre-provisioning state is incomplete, removing",
			zap.String("path", srcPath))
		os.Remove(srcPath) //nolint:errcheck
		return
	}

	// An import repeats at every boot while its file cannot be deleted. Only the
	// first one is a new enrollment.
	key, err := os.ReadFile(filepath.Join(configPath, "device-key.pem"))
	if err != nil || string(key) != state.KeyPEM {
		if err := services.ClearBuildHostRole(configPath); err != nil {
			logger.Error("Failed to turn the build-host role off", zap.Error(err))
			return
		}
	}

	// Flashing is an explicit local reset. Valid first-boot provisioning may
	// replace prior recovery state; it does not perform Cloud cleanup.
	if err := services.WriteDeviceKey(configPath, []byte(state.KeyPEM)); err != nil {
		logger.Error("Failed to write device key from config partition",
			zap.String("configPath", configPath), zap.Error(err))
		return
	}

	// The private key belongs only in device-key.pem. Commit enrollment after
	// that file is durable, and preserve identical files if an import is retried.
	if err := services.WriteProvisioningState(configPath, data); err != nil {
		logger.Error("Failed to write provisioning.json from config partition", zap.Error(err))
		return
	}

	if err := os.Remove(srcPath); err != nil {
		logger.Warn("Failed to remove pre-provisioning state from config partition",
			zap.String("path", srcPath), zap.Error(err))
	}

	logger.Info("Applied pre-provisioned state from config partition",
		zap.String("cloudHost", state.CloudHost),
		zap.Int32("orgId", state.OrgID),
		zap.Int32("assetId", state.AssetID),
	)
}

// Apply checks the config partition for a pending agent binary, WiFi config, and
// pre-provisioning state, applying them in order. If a binary update is installed,
// the process exits so systemd can restart it with the new binary.
// configPath is the agent's configuration directory (e.g. /etc/wendy-agent).
func Apply(logger *zap.Logger, configPath string) {
	// The running binary is the target. EvalSymlinks is best effort: it walks
	// every component and fails outright when a parent directory has been torn
	// down under the process, but the unresolved path still names the file.
	installPath := defaultInstallPath
	if exe, err := os.Executable(); err == nil {
		installPath = exe
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			installPath = real
		}
	}
	if inbox, ok := supervisor.InboxFromEnv(); ok {
		// The other handoffs go first: the seed's trial snapshot must already
		// hold the Wi-Fi and enrollment they write, or rejecting it erases them.
		applyHandoffs(logger, configPath)
		if stageSeedForSupervisor(logger, configDir, inbox, configPath) {
			os.Exit(0)
		}
		return
	}
	if applyBinaryUpdate(logger, configDir, installPath) {
		os.Exit(0)
	}
	applyHandoffs(logger, configPath)
}

func applyHandoffs(logger *zap.Logger, configPath string) {
	applyWendyConf(logger, configDir, configPath)
	applyPreProvisioning(logger, configDir, configPath)
	applyClockFloor(logger, configDir, configPath)
	// A seed that cannot be installed stays on the config partition for the
	// installer to replace, and the agent keeps this boot Closed with no key
	// trusted (TrustedKeysSeedError); it never exits, which under the
	// supervisor would end on an image agent that may come up Open.
	trustedKeysSeedErr = applyTrustedKeysSeed(logger, configDir, configPath)
	if trustedKeysSeedErr != nil {
		logger.Error("the owner key seeded at install is not installed; the device stays Closed with no trusted key", zap.Error(trustedKeysSeedErr))
	}
	applyExtensions(logger, configDir)
}

// trustedKeysFile is both the seed's name on the config partition and the
// access file's name in configPath (trustedkeys.FileName).
const trustedKeysFile = "trusted-keys.json"

// trustedKeysSeedApplied in configPath holds the SHA-256 of the last seed
// installed, so a seed whose removal failed is not installed again after the
// owner reopens the device.
const trustedKeysSeedApplied = "trusted-keys.seed-applied"

var trustedKeysSeedErr error

// TrustedKeysSeedError is why a seed on the config partition was not
// installed by Apply, or nil. The agent then treats the device as Closed with
// no trusted key.
func TrustedKeysSeedError() error { return trustedKeysSeedErr }

// applyTrustedKeysSeed installs the access file `wendy os install` placed on
// the config partition as configPath/trusted-keys.json (0600), so the device
// starts Closed with the installer's key as its first owner, then deletes the
// seed.
//
// A device that already has an access file ignores the seed: anyone holding
// the storage can write /config, and it must not become a way to add an owner
// to a device that has one. A seed the agent could not load is left in place
// and not installed. An error means a seed is present but not installed; the
// device must then not start Open.
func applyTrustedKeysSeed(logger *zap.Logger, cfgDir, configPath string) error {
	src := filepath.Join(cfgDir, trustedKeysFile)
	data, err := os.ReadFile(src)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading %s: %w", src, err)
	}
	sum := sha256.Sum256(data)
	applied := filepath.Join(configPath, trustedKeysSeedApplied)
	if prev, err := os.ReadFile(applied); err == nil && string(prev) == hex.EncodeToString(sum[:]) {
		logger.Warn("configpartition: the seed on the config partition was installed before; removing it")
		os.Remove(src) //nolint:errcheck
		return nil
	}
	dst := filepath.Join(configPath, trustedKeysFile)
	if _, err := os.Lstat(dst); err == nil {
		logger.Warn("configpartition: device already has trusted keys; ignoring and removing the seed on the config partition")
		os.Remove(src) //nolint:errcheck
		return nil
	}
	if err := trustedkeys.Validate(data); err != nil {
		return fmt.Errorf("the seed %s is unusable; reinstall with a fresh one: %w", src, err)
	}
	if err := os.MkdirAll(configPath, 0o700); err != nil {
		return err
	}
	if err := atomicfile.Write(dst, data, 0o600); err != nil {
		return fmt.Errorf("installing trusted keys: %w", err)
	}
	if err := atomicfile.Write(applied, []byte(hex.EncodeToString(sum[:])), 0o600); err != nil {
		logger.Warn("configpartition: cannot record the installed seed", zap.Error(err))
	}
	if err := os.Remove(src); err != nil {
		logger.Warn("configpartition: failed to remove trusted keys seed", zap.Error(err))
	}
	logger.Info("configpartition: installed the owner key seeded at install; the device starts Closed")
	return nil
}

// applyClockFloor copies clock_floor from cfgDir (the FAT32 config partition,
// written by the CLI at flash time) into configPath (the agent's private config
// directory, e.g. /etc/wendy-agent), so the agent can read it as a startup time
// floor.
func applyClockFloor(logger *zap.Logger, cfgDir, configPath string) {
	src := filepath.Join(cfgDir, "clock_floor")
	data, err := os.ReadFile(src)
	if err != nil {
		return // file absent — not an error on images that predate this feature
	}
	// The config directory may not exist yet on first boot: provisioning
	// (which creates it) can run after us or not at all on a fresh image,
	// and without the floor a no-RTC device boots months in the past.
	if err := os.MkdirAll(configPath, 0o700); err != nil {
		if logger != nil {
			logger.Error("configpartition: failed to create config dir for clock_floor", zap.Error(err))
		}
		return
	}
	dst := filepath.Join(configPath, "clock_floor")
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		if logger != nil {
			logger.Error("configpartition: failed to write clock_floor", zap.Error(err))
		}
	}
}

// seededExtension is one driver add-on declared in the config partition's
// extensions.json. It mirrors the registry's resolution shape: the agent
// fetches and verifies the .raw itself.
//
// Nothing in the tree writes this file yet, so the path below is reachable only
// by placing it on the config partition by hand. It also fails closed until a
// signing key is embedded — the seed requires a real signature.
type seededExtension struct {
	Name          string   `json:"name"`
	KernelVersion string   `json:"kernel_version,omitempty"`
	SHA256        string   `json:"sha256,omitempty"`
	Signature     string   `json:"signature,omitempty"` // base64 detached signature
	ArtifactURL   string   `json:"artifact_url"`
	ModulesLoad   []string `json:"modules_load,omitempty"`
}

// applyExtensions checks cfgDir for an extensions.json placed on the config
// partition at imaging time and installs each declared driver add-on
// (fetch -> verify sha256 + signature -> place on /data -> apply), then deletes
// the source (consume-and-erase). Absent file is the normal case and a no-op.
func applyExtensions(logger *zap.Logger, cfgDir string) {
	srcPath := filepath.Join(cfgDir, "extensions.json")
	data, err := os.ReadFile(srcPath)
	if os.IsNotExist(err) {
		return
	}
	// Consume-and-erase FIRST: whatever happens below, the seed is gone, so a bad
	// or unreachable entry can never re-wedge subsequent boots (e.g. if the device
	// is power-cycled while a fetch is in flight).
	if rmErr := os.Remove(srcPath); rmErr != nil {
		logger.Warn("Failed to remove seeded extensions from config partition",
			zap.String("path", srcPath), zap.Error(rmErr))
	}
	if err != nil {
		logger.Error("Failed to read seeded extensions from config partition",
			zap.String("path", srcPath), zap.Error(err))
		return
	}

	var exts []seededExtension
	if err := json.Unmarshal(data, &exts); err != nil {
		logger.Error("Failed to parse seeded extensions", zap.Error(err))
		return
	}
	if len(exts) == 0 {
		return
	}

	// This runs on the boot path before the network is reliably up, so bound the
	// whole batch: a slow or unreachable artifact URL must not stall startup. A
	// dropped seed is recoverable later via `wendy device drivers install`.
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	svc := services.NewSeedDriverService(logger)
	linkDeadline := time.Now().Add(seedLinkWait)
	for _, e := range exts {
		sig, decErr := base64.StdEncoding.DecodeString(e.Signature)
		if decErr != nil {
			logger.Error("Skipping seeded driver with invalid signature encoding",
				zap.String("name", e.Name), zap.Error(decErr))
			continue
		}
		spec := services.DriverInstallSpec{
			Name:          e.Name,
			KernelVersion: e.KernelVersion,
			SHA256:        e.SHA256,
			Signature:     sig,
			ArtifactURL:   e.ArtifactURL,
			ModulesLoad:   e.ModulesLoad,
		}
		// This Apply() registers WiFi just above, so the link may not be up for the
		// first fetch. The seed is already erased, so retry rather than lose it;
		// briefly, because nothing is served until this returns.
		var err error
		for delay := time.Second; ; delay *= 2 {
			if err = svc.InstallFromURL(ctx, spec); err == nil || !linkNotReady(err) {
				break
			}
			if time.Now().Add(delay).After(linkDeadline) {
				break
			}
			time.Sleep(delay)
		}
		if err != nil {
			logger.Error("Failed to apply seeded driver",
				zap.String("name", e.Name), zap.Error(err))
			continue
		}
		logger.Info("Applied seeded driver add-on", zap.String("name", e.Name))
	}
}

// seedLinkWait bounds how long a seeded install waits for a still-associating
// link. Kept short deliberately: applyExtensions runs synchronously before the
// agent starts serving, so an unreachable artifact URL delays every RPC by this
// much. Long enough for DHCP after association, far short of the batch budget.
const seedLinkWait = 15 * time.Second

// linkNotReady reports whether err is the link still coming up (DNS or connect),
// as opposed to a validation, verification or apply failure.
func linkNotReady(err error) bool {
	// The SSRF guard rejects from inside the dialer, which wraps it in
	// *net.OpError too; retrying that just re-probes the blocked address.
	if strings.Contains(err.Error(), "refusing to fetch") {
		return false
	}
	var dnsErr *net.DNSError
	var opErr *net.OpError
	return errors.As(err, &dnsErr) || errors.As(err, &opErr)
}

// PersistDeviceUUID writes the enrolled certificate's device UUID to
// /etc/wendyos/device-uuid and into the _wendyos._udp id= TXT record, so mDNS
// advertises the same id the certificate proves (WDY-3919). It does not
// restart avahi, which reloads a changed service file on its own. A
// legacy asset certificate carries no device UUID and leaves both untouched.
func PersistDeviceUUID(logger *zap.Logger, certPEM string) {
	if err := persistDeviceUUID("/", defaultAvahiServiceDir, certPEM); err != nil {
		logger.Warn("Could not persist the device UUID", zap.Error(err))
	}
}

func persistDeviceUUID(root, serviceDir, certPEM string) error {
	chain, err := certs.ParseCertsFromPEM([]byte(certPEM))
	if err == nil && len(chain) == 0 {
		err = errors.New("no certificate")
	}
	if err != nil {
		return fmt.Errorf("parsing device certificate: %w", err)
	}
	device, err := meshid.DeviceFromCert(chain[0])
	if err != nil {
		return nil // legacy asset certificate: no device UUID to persist
	}
	id := device.UUID().String()
	uuidPath := filepath.Join(root, "etc/wendyos/device-uuid")
	if old, _ := os.ReadFile(uuidPath); strings.TrimSpace(string(old)) != id {
		// generate-hostname.sh falls back to the device-uuid suffix when the
		// device has no explicit hostname or device-name; pin the name it
		// answers by now so the new UUID does not rename it at the next boot.
		if err := pinCurrentHostname(root); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(uuidPath), 0o755); err != nil {
			return err
		}
		if err := writeDeviceIdentityFile(uuidPath, []byte(id+"\n")); err != nil {
			return err
		}
	}

	unlock := services.LockAvahiServiceFile()
	defer unlock()
	entries, err := os.ReadDir(serviceDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		serviceFile := filepath.Join(serviceDir, e.Name())
		data, err := os.ReadFile(serviceFile)
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".service") || err != nil || !strings.Contains(string(data), "_wendyos._udp") {
			continue
		}
		content := replaceTXTRecord(string(data), "id", id)
		if content == string(data) {
			return nil
		}
		return writeDeviceIdentityFile(serviceFile, []byte(content))
	}
	return nil
}

func pinCurrentHostname(root string) error {
	explicit := filepath.Join(root, "etc/wendy-agent/hostname")
	for _, named := range []string{explicit, filepath.Join(root, "etc/wendyos/device-name")} {
		info, err := os.Stat(named)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("hostname source %s is not a regular file", named)
		}
		data, err := os.ReadFile(named)
		if err != nil {
			return err
		}
		// The boot script ignores empty name files and derives a name from the
		// UUID instead. Merely finding the file does not preserve that name.
		if strings.TrimSpace(string(data)) != "" {
			return nil
		}
	}
	hostname, err := os.Hostname()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(explicit), 0o755); err != nil {
		return err
	}
	return writeDeviceIdentityFile(explicit, []byte(hostname+"\n"))
}

// Keep persistence links intact and make the hostname pin durable before the
// device UUID changes. A torn hostname/UUID/XML write must not survive a reboot.
func writeDeviceIdentityFile(path string, data []byte) error {
	target, err := atomicfile.ResolveWritePath(path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	return atomicfile.Write(target, data, 0644)
}
