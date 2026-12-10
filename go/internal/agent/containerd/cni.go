package containerd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"syscall"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/errdefs"
	"github.com/containernetworking/plugins/plugins/ipam/host-local/backend/disk"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/zap"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

const (
	cniStateDir = "/run/wendy/cni"

	// CNIBinDir is the directory the agent maintains with "bridge" and
	// "host-local" symlinks that point back at its own running executable
	// (see ensureCNIBinDir in cmd/wendy-agent, invoked at daemon startup).
	// CNIAdd/CNIDel set CNI_PATH to this directory so the vendored bridge
	// plugin's IPAM delegation (it execs "host-local" via CNI_PATH) also
	// resolves back into the agent binary rather than a third-party
	// /opt/cni/bin binary.
	CNIBinDir = "/run/wendy/cni/bin"

	// cniSystemPathDirs are appended to PATH (after CNIBinDir) for the bridge
	// exec below. The vendored bridge plugin shells out to the real
	// "iptables" for NAT/masquerade rules, which lives here, not in
	// CNIBinDir. These are standard root-owned system directories — not
	// writable by an unrelated/unprivileged process — so including them
	// doesn't reopen the PATH-hijack risk that restricting PATH to CNIBinDir
	// alone was guarding against (SOC2-CC6, NIST-SC-7, ISO27001-A.8).
	cniSystemPathDirs = ":/usr/sbin:/usr/bin:/sbin:/bin"

	// selfExePath execs the exact inode of the currently-running process.
	// Unlike a path such as /opt/cni/bin/bridge, this is TOCTOU-safe by
	// construction — the kernel resolves it to the already-running agent
	// binary, so there is no window in which a third party could swap the
	// target between a check and the exec, and no third-party binary to pin
	// a digest for (SOC2-CC6, ISO27001-A.8, NIST-SI-3).
	selfExePath = "/proc/self/exe"
)

// serviceNamePattern is the allowlist for service names written into
// /etc/hosts. Only ASCII alphanumeric, hyphen, and underscore are permitted to
// prevent tab/newline/space injection that would corrupt the hosts file
// (SOC2-CC6, ISO27001-A.8, NIST-SI-10).
var serviceNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`)

// cniResult is a minimal subset of the CNI ADD result.
type cniResult struct {
	IPs []struct {
		Address string `json:"address"` // CIDR notation, e.g. "10.x.y.z/28"
	} `json:"ips"`
}

// netnsPathPattern accepts the three netns path forms used in this package:
//   - /proc/{pid}/ns/net          — direct procfs reference
//   - /proc/self/fd/{n}           — fd-anchored reference (prevents PID-reuse races)
//   - /run/wendy/netns/{ctrID}    — bind-mounted path (spec-compliant for CNI plugins)
var netnsPathPattern = regexp.MustCompile(`^(/proc/\d+/ns/net|/proc/self/fd/\d+|/run/wendy/netns/[a-zA-Z0-9][a-zA-Z0-9._@-]{0,319})$`)

// containerIDPattern is an allowlist for CNI containerID values. Wendy
// container IDs are either a bare appID or "{appID}@{serviceName}", so valid
// characters are letters, digits, dot, underscore, hyphen, and '@'.
// This allowlist replaces a previous denylist that blocked only a few
// characters; an allowlist is more robust against unforeseen CNI plugin
// behaviour (SOC2-CC6, ISO27001-A.8, NIST-SI-10).
var containerIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._@-]{0,319}$`)

// cniSubnetRegistryPath is the persistent file mapping appID → subnet.
// Declared as a var (not const) so tests can redirect it to a temp directory.
var cniSubnetRegistryPath = cniStateDir + "/subnets.json"

// allocateSubnet returns the /28 subnet for an appID. It maintains a
// persistent registry so that:
//   - The same appID always gets the same subnet (stable CNI config).
//   - A collision with an existing entry for a different appID is detected
//     and rejected immediately rather than silently routing cross-app traffic
//     (SOC2-CC6, ISO27001-A.8, NIST-SC-7).
//
// The read-modify-write is serialised with an exclusive flock on a companion
// lock file to prevent two concurrent app starts from both reading the same
// unallocated subnet and writing conflicting entries (SOC2-CC6, NIST-SC-7).
//
// Four bytes of SHA-256 are used as the initial candidate. If a collision is
// detected the candidate is rejected and an error is returned.
func allocateSubnet(appID string) (string, error) {
	registryPath := cniSubnetRegistryPath
	stateDir := filepath.Dir(registryPath)
	// 0o700: owner-only. subnets.json maps every appID to its subnet, which is
	// internal routing topology. Group-0 access would expose this inventory to
	// any setgid binary or GID-0 daemon on the host (SOC2-CC6, NIST-SC-7,
	// ISO27001-A.8).
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return "", fmt.Errorf("creating CNI state dir: %w", err)
	}
	// Explicit chmod covers pre-existing directories (MkdirAll is a no-op for
	// them and would leave a previously-wider mode unchanged).
	if err := os.Chmod(stateDir, 0o700); err != nil {
		return "", fmt.Errorf("setting permissions on CNI state dir: %w", err)
	}

	// Serialise concurrent read-modify-writes with an exclusive file lock.
	// A companion lock file (not the registry itself) is used so the lock
	// remains valid across the atomic rename that replaces subnets.json
	// (SOC2-CC6, NIST-SC-7, ISO27001-A.8).
	lockF, err := os.OpenFile(registryPath+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", fmt.Errorf("opening CNI registry lock: %w", err)
	}
	defer func() {
		if closeErr := lockF.Close(); closeErr != nil {
			zap.L().Warn("failed to close CNI registry lock file", zap.Error(closeErr))
		}
	}()
	if err := syscall.Flock(int(lockF.Fd()), syscall.LOCK_EX); err != nil {
		return "", fmt.Errorf("locking CNI registry: %w", err)
	}
	defer syscall.Flock(int(lockF.Fd()), syscall.LOCK_UN) //nolint:errcheck

	// Load the existing registry; a corrupted file is a hard error rather than
	// a silent reset to avoid masking filesystem or write failures.
	registry := map[string]string{}
	if data, err := os.ReadFile(registryPath); err == nil {
		if jsonErr := json.Unmarshal(data, &registry); jsonErr != nil {
			return "", fmt.Errorf("CNI subnet registry corrupted (%w): delete %s to reset", jsonErr, registryPath)
		}
	}

	// Return already-assigned subnet for this appID.
	if existing, ok := registry[appID]; ok {
		return existing, nil
	}

	// Compute a /28 candidate from 4 SHA-256 bytes.  When the derived /24 is
	// full, extend probing into adjacent /24s by incrementing b3 (then b2) to
	// prevent a targeted DoS where an attacker registers 16 apps that all hash
	// to the same b2.b3 prefix and exhausts allocation for a victim appID.
	// Each outer step covers 16 /28 blocks in one /24; up to 256 /24s are tried
	// within the same b2 octet before failing (SOC2-CC6, NIST-SC-7, ISO27001-A.8).
	h := sha256.Sum256([]byte(appID))
	b2 := h[0]
	b3Start := h[1]
	b4base := (h[2] ^ h[3]) & 0xF0

	allocated := make(map[string]struct{}, len(registry))
	for _, s := range registry {
		allocated[s] = struct{}{}
	}

	var candidate string
outer:
	for b3Offset := 0; b3Offset < 256; b3Offset++ {
		b3 := byte((int(b3Start) + b3Offset) & 0xFF)
		for probe := 0; probe < 16; probe++ {
			b4 := byte((int(b4base)+probe*0x10)&0xFF) & 0xF0
			c := fmt.Sprintf("10.%d.%d.%d/28", b2, b3, b4)
			if _, taken := allocated[c]; !taken {
				candidate = c
				break outer
			}
		}
	}
	if candidate == "" {
		return "", fmt.Errorf("all /28 subnets in 10.%d.x.0/8 are allocated — consider releasing unused apps (SOC2-CC6, NIST-SC-7)", b2)
	}

	// Persist the new assignment atomically via temp-file + rename so the
	// registry is never partially written (SOC2-CC6, NIST-SC-7).
	registry[appID] = candidate
	data, err := json.Marshal(registry)
	if err != nil {
		return "", fmt.Errorf("marshalling CNI subnet registry: %w", err)
	}
	// LockOSThread + Umask(0) ensures os.CreateTemp creates the file with the
	// kernel-assigned 0600 mode (before umask), closing the window between file
	// creation and the subsequent Chmod call (SOC2-CC6, NIST-SI-10).
	runtime.LockOSThread()
	oldUmask := syscall.Umask(0)
	tmp, err := os.CreateTemp(stateDir, ".subnets-*.json.tmp")
	syscall.Umask(oldUmask)
	runtime.UnlockOSThread()
	if err != nil {
		return "", fmt.Errorf("creating temp CNI registry: %w", err)
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", fmt.Errorf("chmod temp CNI registry: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", fmt.Errorf("writing temp CNI registry: %w", err)
	}
	tmp.Close()
	if err := os.Rename(tmpName, registryPath); err != nil {
		os.Remove(tmpName)
		return "", fmt.Errorf("renaming temp CNI registry: %w", err)
	}
	return candidate, nil
}

// bridgeName returns a Linux network interface name for the app's CNI bridge.
// The kernel limit is 15 chars (IFNAMSIZ-1). Short appIDs that fit are embedded
// directly; longer ones fall back to an 8-hex-digit SHA-256 prefix for uniform
// distribution (birthday collision probability ~0.12% at 100 apps).
// cniDuplicateAllocation reports whether a CNI plugin's stdout indicates the
// host-local IPAM refused to re-allocate an IP the container already holds.
// host-local emits code 999 with "duplicate allocation is not allowed" / "has
// been allocated" in this case.
func cniDuplicateAllocation(stdout string) bool {
	return strings.Contains(stdout, "duplicate allocation is not allowed") ||
		strings.Contains(stdout, "has been allocated")
}

func bridgeName(appID string) string {
	const prefix = "wendy-br-"
	if len(prefix)+len(appID) <= 15 {
		return prefix + appID
	}
	h := sha256.Sum256([]byte(appID))
	return fmt.Sprintf("wendy-%08x", binary.BigEndian.Uint32(h[:4]))
}

// validateCNIInputs provides defence-in-depth validation of the values that
// reach the CNI exec environment, guarding against any future caller that
// bypasses the RPC-layer ValidateAppID check (SOC2-CC6, NIST-SI-10).
func validateCNIInputs(appID, containerID, netnsPath string) error {
	if err := appconfig.ValidateAppID(appID); err != nil {
		return fmt.Errorf("CNI: %w", err)
	}
	if !containerIDPattern.MatchString(containerID) {
		return fmt.Errorf("CNI: containerID %q does not match allowed pattern (letters, digits, '.', '_', '@', '-'; 1–320 chars)", containerID)
	}
	if !netnsPathPattern.MatchString(netnsPath) {
		return fmt.Errorf("CNI: netnsPath %q does not match expected pattern", netnsPath)
	}
	return nil
}

// buildBridgeCNIConfig returns the JSON config string for the CNI bridge plugin.
func buildBridgeCNIConfig(appID, subnet string, defaultGateway, virtual bool) string {
	cfg := map[string]interface{}{
		"cniVersion": "0.4.0",
		"name":       "wendy-" + appID,
		"type":       "bridge",
		"bridge":     bridgeName(appID), // capped at 15 chars (IFNAMSIZ-1)
		// Merely assigning the bridge gateway does not install a default
		// route in the app namespace. The vendored bridge plugin adds and
		// verifies that route only with isDefaultGateway. Only Internet-enabled
		// bridge apps receive it; mesh apps retain their scoped service routes.
		"isGateway":           true,
		"isDefaultGateway":    defaultGateway,
		"virtualIngressGuard": virtual,
		"ipMasq":              true,
		"ipam": map[string]interface{}{
			"type":    "host-local",
			"subnet":  subnet,
			"dataDir": cniStateDir + "/" + appID,
		},
	}
	b, _ := json.Marshal(cfg)
	return string(b)
}

func buildBridgeCNICheckConfig(appID, subnet, result string, defaultGateway, virtual bool) (string, error) {
	var prevResult any
	if len(result) == 0 || len(result) > cniStdoutLimit || json.Unmarshal([]byte(result), &prevResult) != nil {
		return "", fmt.Errorf("invalid CNI previous result")
	}
	if defaultGateway {
		var proof struct {
			Routes []struct{ Dst, GW string }
		}
		_, network, err := net.ParseCIDR(subnet)
		if err != nil || network.IP.To4() == nil {
			return "", fmt.Errorf("invalid CNI subnet")
		}
		gateway := append(net.IP(nil), network.IP.To4()...)
		gateway[3]++ // allocated /28: first host is the bridge gateway
		if json.Unmarshal([]byte(result), &proof) != nil {
			return "", fmt.Errorf("invalid CNI route proof")
		}
		found := false
		for _, route := range proof.Routes {
			found = found || (route.Dst == "0.0.0.0/0" && route.GW == gateway.String())
		}
		if !found {
			return "", fmt.Errorf("CNI proof lacks the required bridge default route")
		}
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(buildBridgeCNIConfig(appID, subnet, defaultGateway, virtual)), &cfg); err != nil {
		return "", err
	}
	cfg["prevResult"] = prevResult
	b, err := json.Marshal(cfg)
	return string(b), err
}

// cniStdoutLimit is the maximum bytes read from the CNI plugin's stdout.
// A valid CNI ADD response is well under 1 KB; this cap prevents memory
// exhaustion if the vendored plugin logic ever emits unexpectedly large
// output (SOC2-CC6, NIST-SI-10: input bounds enforcement).
const cniStdoutLimit = 64 << 10 // 64 KB

// warnSubnetCollision checks whether the allocated /28 subnet overlaps with
// any address already assigned to a network interface on this host. A collision
// means two apps would share the same bridge subnet, causing routing conflicts.
// The allocation is deterministic so we cannot change it here; we log a warning
// so operators can detect and resolve the conflict (SOC2-CC6, NIST-SC-7).
func warnSubnetCollision(logger *zap.Logger, appID, subnet string) {
	_, allocNet, err := net.ParseCIDR(subnet)
	if err != nil {
		return // malformed subnet is caught elsewhere
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return // best-effort; failure to list interfaces is not fatal here
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip != nil && allocNet.Contains(ip) {
				logger.Warn("CNI subnet collision detected",
					zap.String("app_id", appID),
					zap.String("allocated_subnet", subnet),
					zap.String("conflicting_interface", iface.Name),
					zap.String("conflicting_ip", ip.String()))
			}
		}
	}
}

// CNIAdd calls the vendored CNI bridge plugin ADD for a container, returning
// its assigned IP address. netnsPath is the container's network namespace
// path (e.g. /proc/self/fd/{n} for fd-anchored references, or
// /proc/{pid}/ns/net).
//
// The agent execs itself (selfExePath, i.e. /proc/self/exe) with argv0
// overridden to "bridge" rather than shelling out to a third-party
// /opt/cni/bin/bridge binary. /proc/self/exe always resolves to the exact
// inode of the currently-running agent process, so there is no TOCTOU
// window and — because the exec path never leaves the agent's own already-
// running, already-trusted code — no third-party binary to pin a digest for
// (SOC2-CC6, ISO27001-A.8, NIST-SI-3). CNI_PATH points at CNIBinDir, where
// the agent maintains "bridge"/"host-local" symlinks back at itself (see
// ensureCNIBinDir in cmd/wendy-agent), so the vendored bridge plugin's IPAM
// delegation (it execs "host-local" via CNI_PATH) also resolves back into
// this same binary instead of a third-party binary.
func (c *Client) CNIAdd(ctx context.Context, appID, containerID, netnsPath string, defaultGateway, virtual bool) (string, string, error) {
	if err := validateCNIInputs(appID, containerID, netnsPath); err != nil {
		return "", "", err
	}

	subnet, err := allocateSubnet(appID)
	if err != nil {
		return "", "", err
	}
	c.reconcileLANReplyGuards(ctx)
	warnSubnetCollision(c.logger, appID, subnet)
	cfgJSON := buildBridgeCNIConfig(appID, subnet, defaultGateway, virtual)

	// Defence-in-depth NUL guard: validateCNIInputs uses allowlist regexes
	// that already exclude NUL, but an explicit check at the exec boundary
	// prevents a kernel-level env truncation if a NUL ever reaches here via a
	// future bypass (SOC2-CC6, NIST-SC-7, ISO27001-A.8).
	if strings.ContainsRune(containerID, '\x00') || strings.ContainsRune(netnsPath, '\x00') {
		return "", "", fmt.Errorf("CNI ADD: NUL byte in containerID or netnsPath rejected")
	}

	// runAddOnce execs the vendored bridge plugin (via self-exec) for one ADD
	// attempt and returns its stdout, stderr, and run error.
	runAddOnce := func() (stdoutStr, stderrStr string, runErr error) {
		cmd := exec.CommandContext(ctx, selfExePath)
		// argv0 "bridge" is what cniPluginName (cmd/wendy-agent) matches on to
		// dispatch this re-exec of the agent into the vendored bridge plugin
		// logic instead of starting the daemon.
		cmd.Args = []string{"bridge"}
		cmd.Dir = "/" // prevent relative-path resolution from an attacker-controlled cwd
		cmd.Stdin = strings.NewReader(cfgJSON)
		cmd.Env = []string{
			// Explicit minimal environment — never inherit the agent's environment,
			// which may contain credentials or Wendy-internal tokens (SOC2-CC6, NIST-SC-7).
			// CNI_PATH is restricted to CNIBinDir, which contains only symlinks
			// back to this agent binary, so bridge/host-local delegation can
			// never resolve to a third-party binary. PATH additionally includes
			// the standard system sbin/bin directories (root-owned, not writable
			// by unrelated processes, so this doesn't reopen the PATH-hijack risk
			// CNIBinDir-only was guarding against) because the vendored bridge
			// plugin shells out to the real "iptables" for NAT/masquerade rules.
			"PATH=" + CNIBinDir + cniSystemPathDirs,
			"CNI_COMMAND=ADD",
			"CNI_CONTAINERID=" + containerID,
			"CNI_NETNS=" + netnsPath,
			"CNI_IFNAME=eth0",
			"CNI_PATH=" + CNIBinDir,
		}
		// Bound stdout to cniStdoutLimit to guard against unbounded output
		// exhausting agent memory.
		var stdoutBuf, stderrBuf bytes.Buffer
		cmd.Stdout = &limitedWriter{w: &stdoutBuf, remaining: cniStdoutLimit, cap: cniStdoutLimit}
		cmd.Stderr = &stderrBuf
		runErr = cmd.Run()
		return stdoutBuf.String(), stderrBuf.String(), runErr
	}

	stdoutStr, stderrStr, runErr := runAddOnce()
	// host-local refuses to re-allocate an IP a container already holds
	// ("duplicate allocation is not allowed"). This happens when a prior ADD
	// allocated an IP but the container later crashed/restarted and the
	// monitor re-runs ADD without an intervening DEL. Release the stale lease
	// with a DEL and retry once so container restarts are idempotent.
	if runErr != nil && cniDuplicateAllocation(stdoutStr) {
		c.logger.Warn("CNI ADD hit a stale IPAM lease; releasing and retrying",
			zap.String("app_id", appID), zap.String("container_id", containerID))
		_ = c.CNIDel(ctx, appID, containerID, netnsPath)
		stdoutStr, stderrStr, runErr = runAddOnce()
	}

	if runErr != nil {
		// Sanitize before logging to prevent log injection from a rogue CNI
		// binary (newlines, ANSI codes, JSON-alike content) (SOC2-CC6, NIST-SI-10).
		// CNI plugins report errors as a JSON body on stdout (not stderr), so
		// surface both — otherwise a plugin failure looks like a bare
		// "exit status 1" with empty stderr and no cause.
		c.logger.Warn("CNI ADD failed",
			zap.String("app_id", appID),
			zap.String("container_id", containerID),
			zap.String("stdout", sanitizeForLog(stdoutStr, 1024)),
			zap.String("stderr", sanitizeForLog(stderrStr, 512)),
			zap.Error(runErr))
		return "", "", fmt.Errorf("CNI ADD failed for %s/%s; see agent logs for details", appID, containerID)
	}

	var result cniResult
	if err := json.Unmarshal([]byte(stdoutStr), &result); err != nil {
		return "", "", fmt.Errorf("parsing CNI ADD result for %s/%s: %w", appID, containerID, err)
	}
	if len(result.IPs) == 0 {
		return "", "", fmt.Errorf("CNI ADD returned no IPs for %s/%s", appID, containerID)
	}
	rawIP, _, _ := strings.Cut(result.IPs[0].Address, "/")
	// Validate and normalise the IP before using it in /etc/hosts bind-mounts.
	// An unvalidated string from CNI stdout could contain newlines or tabs that
	// poison the hosts file injected into sibling containers (SOC2-CC6, NIST-SC-7).
	parsed := net.ParseIP(rawIP)
	if parsed == nil {
		return "", "", fmt.Errorf("CNI ADD returned invalid IP %q for %s/%s", rawIP, appID, containerID)
	}
	ip := parsed.String()
	c.logger.Info("CNI ADD: assigned IP",
		zap.String("app_id", appID),
		zap.String("container_id", containerID),
		zap.String("ip", ip))
	return ip, stdoutStr, nil
}

// CNICheck asks the same vendored bridge and host-local plugins used for ADD
// to verify the complete persisted setup before it is reused.
func (c *Client) CNICheck(ctx context.Context, appID, containerID, netnsPath, result string, defaultGateway, virtual bool) error {
	if err := validateCNIInputs(appID, containerID, netnsPath); err != nil {
		return err
	}
	subnet, err := allocateSubnet(appID)
	if err != nil {
		return err
	}
	cfgJSON, err := buildBridgeCNICheckConfig(appID, subnet, result, defaultGateway, virtual)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, selfExePath)
	cmd.Args = []string{"bridge"}
	cmd.Dir = "/"
	cmd.Stdin = strings.NewReader(cfgJSON)
	cmd.Env = []string{
		"PATH=" + CNIBinDir + cniSystemPathDirs,
		"CNI_COMMAND=CHECK",
		"CNI_CONTAINERID=" + containerID,
		"CNI_NETNS=" + netnsPath,
		"CNI_IFNAME=eth0",
		"CNI_PATH=" + CNIBinDir,
	}
	var output bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &output, remaining: cniStdoutLimit, cap: cniStdoutLimit}
	cmd.Stderr = &limitedWriter{w: &output, remaining: cniStdoutLimit, cap: cniStdoutLimit}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("CNI CHECK failed for %s/%s: %w (%s)", appID, containerID, err, sanitizeForLog(output.String(), 512))
	}
	return nil
}

// limitedWriter is an io.Writer that returns an error if more than `cap`
// bytes are written. Unlike silent truncation, an error causes cmd.Run() to
// fail, preventing a truncated (potentially garbage) buffer from being parsed
// as a valid CNI result (SOC2-CC6, NIST-SI-10: fail-safe over silent discard).
type limitedWriter struct {
	w         io.Writer
	remaining int
	cap       int
}

func (lw *limitedWriter) Write(p []byte) (int, error) {
	if lw.remaining <= 0 || len(p) > lw.remaining {
		return 0, fmt.Errorf("CNI plugin output exceeded %d-byte safety limit", lw.cap)
	}
	n, err := lw.w.Write(p)
	lw.remaining -= n
	return n, err
}

// hostsFileContent renders a hosts file: 127.0.0.1 localhost, then one line
// per service name → IP mapping. Entries are in sorted order for determinism.
func hostsFileContent(serviceIPs map[string]string) []byte {
	var sb strings.Builder
	sb.WriteString("127.0.0.1\tlocalhost\n")
	names := make([]string, 0, len(serviceIPs))
	for n := range serviceIPs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		// Allowlist: reject any service name that does not match the hostname
		// character set. This prevents space, tab, newline, Unicode tricks, or
		// any other character from injecting extra fields or lines into the file
		// (SOC2-CC6, ISO27001-A.8, NIST-SI-10).
		if !serviceNamePattern.MatchString(name) {
			continue
		}
		// Re-validate the IP at the write site as defence-in-depth; the primary
		// validation happens in CNIAdd but a future code path could bypass it.
		ip := serviceIPs[name]
		if net.ParseIP(ip) == nil {
			continue
		}
		fmt.Fprintf(&sb, "%s\t%s\n", ip, name)
	}
	return []byte(sb.String())
}

// maxHostsFileSize is far above any hosts file the agent writes (an app's /28
// holds 13 services). A larger file at the path is not the agent's.
const maxHostsFileSize = 64 << 10

// writeHostsFile makes the hosts file at path list serviceIPs, in place,
// creating the file only if it is missing. Running containers have the file
// bind-mounted as /etc/hosts and a mount stays on the file it was given, so
// the file is never replaced or removed: content renamed over it would only
// reach containers created afterwards (WDY-4452).
//
// A container may read the file at any moment. The content before the first
// changed byte is not written at all, which always covers the localhost line.
// The rest goes down in one write, padded with newlines to the old length when
// the content shrank, and only then is the padding cut off. So the file is
// never empty and never ends in the remains of an old line. A read that
// overlaps the write can still get old and new bytes mixed after the first
// changed byte, in that one read.
//
// Since the write goes into the file at path instead of replacing it, that
// file must be the agent's own: opened without following a symbolic link, a
// regular file, and with no second name that the write would also change.
func writeHostsFile(path string, serviceIPs map[string]string) error {
	content := hostsFileContent(serviceIPs)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return fmt.Errorf("opening hosts file: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("inspecting hosts file: %w", err)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || !info.Mode().IsRegular() || st.Nlink != 1 || info.Size() > maxHostsFileSize {
		return fmt.Errorf("hosts file %q is not a regular file of the agent's own", path)
	}
	// World-readable because this is a container's /etc/hosts: a process that
	// gave up root inside the container (a database started through gosu, say)
	// has no capability left to read an owner-only file, and would lose every
	// name in it, localhost included. On the host the file stays out of reach
	// in serviceHostsDir, which is created 0700.
	if info.Mode().Perm() != 0o644 {
		if err := f.Chmod(0o644); err != nil {
			return fmt.Errorf("chmod hosts file: %w", err)
		}
	}
	old := make([]byte, info.Size())
	if _, err := io.ReadFull(f, old); err != nil {
		return fmt.Errorf("reading hosts file: %w", err)
	}
	offset, out := hostsFileEdit(old, content)
	if len(out) > 0 {
		if _, err := f.WriteAt(out, int64(offset)); err != nil {
			return fmt.Errorf("writing hosts file: %w", err)
		}
	}
	if len(old) > len(content) {
		if err := f.Truncate(int64(len(content))); err != nil {
			return fmt.Errorf("trimming hosts file: %w", err)
		}
	}
	return nil
}

// updateHostsFile is writeHostsFile for a file that may not be there. A missing
// file stays missing: no container mounts it.
func updateHostsFile(path string, serviceIPs map[string]string) error {
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		return nil
	}
	return writeHostsFile(path, serviceIPs)
}

// hostsFileEdit returns the one write that turns a file holding old into one
// holding content: out, to be written at offset. The write starts at the first
// byte that differs and, where old is longer, runs on to the end of old with
// newlines, which the caller then cuts off.
func hostsFileEdit(old, content []byte) (offset int, out []byte) {
	for offset < len(old) && offset < len(content) && old[offset] == content[offset] {
		offset++
	}
	out = content[offset:]
	if pad := len(old) - len(content); pad > 0 {
		out = append(append([]byte(nil), out...), bytes.Repeat([]byte{'\n'}, pad)...)
	}
	return offset, out
}

// serviceHostsDir holds one hosts file per isolated app, named by its appID
// and bind-mounted into the app's services as /etc/hosts. Tests redirect it to
// a temporary directory.
var serviceHostsDir = "/run/wendy/hosts"

// mountServiceHosts bind-mounts the app's hosts file over /etc/hosts for a
// service of an isolated app (isIsolatedService), so sibling service names
// resolve via CNI-assigned IPs. Any other container keeps its image's
// /etc/hosts. The file lists the services that hold an address now; it is
// rewritten in place as addresses are assigned and released, so every running
// service sees the change (writeHostsFile). Caller must hold c.mu.
func (c *Client) mountServiceHosts(ctx context.Context, spec *localoci.Spec, appCfg *appconfig.AppConfig, appID, serviceName string) error {
	if !isIsolatedService(appCfg.Isolation, serviceName) {
		return nil
	}
	// safeJoin rejects separators and dot-only segments, then verifies the
	// result is directly under the base dir (SOC2-CC6, ISO27001-A.8, NIST-SI-10).
	hostsPath, err := safeJoin(serviceHostsDir, appID)
	if err != nil {
		return fmt.Errorf("security: appID %q produces unsafe hosts path: %w", appID, err)
	}
	// Always create the directory (os.MkdirAll is idempotent) and seed the
	// hosts file with IPs already known from previously-started sibling services.
	// Seeding with existing IPs means containers that start late see a useful
	// /etc/hosts from the first moment rather than an empty file (SOC2-CC6).
	if err := os.MkdirAll(serviceHostsDir, 0o700); err != nil {
		return fmt.Errorf("creating hosts dir: %w", err)
	}
	if err := c.publishServiceHostsLocked(ctx, appID, hostsPath, true); err != nil {
		return fmt.Errorf("initialising hosts file for %s: %w", appID, err)
	}
	localoci.InjectHostsMount(spec, hostsPath)
	return nil
}

// publishServiceHostsLocked makes the app's hosts file at path list
// c.serviceIPs[appID], in place. With create a missing file is created, for
// the container that is about to mount it; without, it stays missing.
//
// When this process could not load the app's addresses
// (loadServiceAddressesLocked), a file that exists is left as it is: there is
// no telling which of its lines belong to services that still run. Caller
// must hold c.mu.
func (c *Client) publishServiceHostsLocked(ctx context.Context, appID, path string, create bool) error {
	if !c.loadServiceAddressesLocked(ctx, appID) {
		if _, err := os.Lstat(path); err == nil || !create {
			return nil
		}
	}
	if create {
		return writeHostsFile(path, c.serviceIPs[appID])
	}
	return updateHostsFile(path, c.serviceIPs[appID])
}

// syncServiceHostsLocked updates the app's hosts file, if it has one, after
// c.serviceIPs[appID] changed. Caller must hold c.mu.
func (c *Client) syncServiceHostsLocked(ctx context.Context, appID string) {
	path, err := safeJoin(serviceHostsDir, appID)
	if err == nil {
		err = c.publishServiceHostsLocked(ctx, appID, path, false)
	}
	if err != nil {
		c.logger.Warn("could not update the service hosts file", zap.String("app_id", appID), zap.Error(err))
	}
}

// loadServiceAddressesLocked completes c.serviceIPs[appID] for an agent
// process that did not start the app's services itself. After an agent restart
// the tasks run on, but their addresses were only in the old process's memory:
// the next hosts-file write would take every running sibling out of every
// running service's /etc/hosts. It runs once per app and process; from then on
// this process sees every address assigned and released.
//
// The addresses come from the app's IPAM store, which the CNI plugin itself
// writes when it assigns and releases them, and only for services whose task
// is running: one that exited while the agent was down keeps its lease until
// its next start or stop, but must not keep its name. The hosts file is not
// consulted: it is the copy being corrected, and it knows nothing of a
// running service whose container was created without the mount.
//
// It reports false, having changed nothing, when containerd or the store
// cannot be read. Caller must hold c.mu.
func (c *Client) loadServiceAddressesLocked(ctx context.Context, appID string) bool {
	if c.serviceIPsLoaded[appID] {
		return true
	}
	fail := func(err error) bool {
		c.logger.Warn("could not load the addresses of running services; leaving the hosts file as it is",
			zap.String("app_id", appID), zap.Error(err))
		return false
	}
	ctrs, err := c.containersForApp(ctx, appID)
	if err != nil {
		return fail(err)
	}
	running := make(map[string]string) // service name → container ID
	for _, ctr := range ctrs {
		labels, err := ctr.Labels(ctx)
		if err != nil {
			return fail(err)
		}
		_, service, err := containerOwnerFromLabels(ctr.ID(), labels)
		if err != nil || !isIsolatedService(labels[labelKeyIsolation], service) {
			continue
		}
		if _, recorded := c.serviceIPs[appID][service]; recorded {
			continue // assigned by this process: newer than anything read here
		}
		up, err := serviceTaskHoldsAddress(ctx, ctr)
		if err != nil {
			return fail(err)
		}
		if up {
			running[service] = ctr.ID()
		}
	}
	leased, err := leasedServiceIPs(appID, running)
	if err != nil {
		return fail(err)
	}
	for service, ip := range leased {
		c.recordServiceIP(appID, service, ip)
	}
	if c.serviceIPsLoaded == nil {
		c.serviceIPsLoaded = make(map[string]bool)
	}
	c.serviceIPsLoaded[appID] = true
	return true
}

// serviceTaskHoldsAddress reports whether the container's task is running or
// paused. A task that is only created is being started, and that start
// records its address itself.
func serviceTaskHoldsAddress(ctx context.Context, ctr containerd.Container) (bool, error) {
	task, err := ctr.Task(ctx, nil)
	if err == nil {
		var st containerd.Status
		if st, err = task.Status(ctx); err == nil {
			return st.Status == containerd.Running || st.Status == containerd.Paused || st.Status == containerd.Pausing, nil
		}
	}
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	return false, err
}

// leasedServiceIPs returns the address the app's IPAM store has leased to each
// of the given containers (service name → container ID in, service name → IP
// out). The store is host-local's, read through its own backend as
// meshRetirementIP does. A container without exactly one IPv4 lease is left
// out.
func leasedServiceIPs(appID string, containers map[string]string) (map[string]string, error) {
	ips := make(map[string]string, len(containers))
	if len(containers) == 0 {
		return ips, nil
	}
	dataDir := filepath.Join(filepath.Dir(cniSubnetRegistryPath), appID)
	// disk.New creates the directory it is given. An app without one has no
	// leases, and must not get one from being looked at.
	if _, err := os.Stat(filepath.Join(dataDir, "wendy-"+appID)); err != nil {
		if os.IsNotExist(err) {
			return ips, nil
		}
		return nil, err
	}
	store, err := disk.New("wendy-"+appID, dataDir)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	if err := store.Lock(); err != nil {
		return nil, err
	}
	defer store.Unlock()
	for service, id := range containers {
		if leased := store.GetByID(id, "eth0"); len(leased) == 1 && leased[0].To4() != nil {
			ips[service] = leased[0].String()
		}
	}
	return ips, nil
}

// dropServiceAddressLocked takes a service out of its app's hosts file. It
// comes before the service's address is released or its task taken down: a
// released address can be assigned to a sibling, and a line left behind would
// then send the service's name to that sibling. labels are the container's;
// anything but a service of an isolated app is left alone. Caller must hold
// c.mu.
func (c *Client) dropServiceAddressLocked(ctx context.Context, containerID string, labels map[string]string) {
	appID, service, err := containerOwnerFromLabels(containerID, labels)
	if err != nil || !isIsolatedService(labels[labelKeyIsolation], service) {
		return
	}
	// Load before forgetting: after an agent restart the load would otherwise
	// find this service, still running, and list it again.
	loaded := c.loadServiceAddressesLocked(ctx, appID)
	delete(c.serviceIPs[appID], service)
	if loaded {
		c.syncServiceHostsLocked(ctx, appID)
	}
}

// serviceHostsMountSource returns the source of the mount mountServiceHosts
// adds, if mounts has it: an /etc/hosts mount whose source is a file directly
// in baseDir. An /etc/hosts mounted from anywhere else is not the agent's.
func serviceHostsMountSource(mounts []specs.Mount, baseDir string) (source string, ok bool) {
	for _, m := range mounts {
		if m.Destination != "/etc/hosts" {
			continue
		}
		if path, err := safeJoin(baseDir, filepath.Base(m.Source)); err == nil && path == m.Source {
			return m.Source, true
		}
	}
	return "", false
}

// recreateServiceHostsForStart puts back the hosts file a container's stored
// spec mounts as /etc/hosts, before container.NewTask needs it. The file lives
// under /run, which a reboot empties while containerd keeps the container and
// its mount, and a start writes it only once the task exists. Without the file
// the runtime refuses to create the task for want of the mount source, and the
// service never starts again. A file that is still there is brought up to
// date in place. The gate is the stored mount itself, as for the resolv.conf
// hooks beside it in StartContainer. Must not be called with c.mu held.
func (c *Client) recreateServiceHostsForStart(ctx context.Context, mounts []specs.Mount) {
	source, ok := serviceHostsMountSource(mounts, serviceHostsDir)
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	err := os.MkdirAll(filepath.Dir(source), 0o700)
	if err == nil {
		// The file is named by its appID (mountServiceHosts).
		err = c.publishServiceHostsLocked(ctx, filepath.Base(source), source, true)
	}
	if err != nil {
		c.logger.Warn("could not recreate the service hosts file before container start",
			zap.String("path", source), zap.Error(err))
	}
}

// CNIDel releases a container's CNI state on existing best-effort lifecycle
// paths. Failed-start rollback uses cniDelChecked so it can retain retry metadata
// and report an incomplete release. Both paths share validation and execution.
func (c *Client) CNIDel(ctx context.Context, appID, containerID, netnsPath string) error {
	if err := c.cniDelChecked(ctx, appID, containerID, netnsPath); err != nil {
		c.logger.Warn("CNI DEL failed (non-fatal)",
			zap.String("app_id", appID), zap.String("container_id", containerID), zap.Error(err))
	}
	return nil
}

// cniDelChecked reports validation, subnet and subprocess errors. A failed DEL
// can have partial effects, including an already released IPAM lease; callers
// must preserve retry metadata and re-prove ownership instead of assuming the
// allocation remains pinned. See CNIAdd for the pinned self-exec dispatch.
func (c *Client) cniDelChecked(ctx context.Context, appID, containerID, netnsPath string) error {
	if err := validateCNIInputs(appID, containerID, netnsPath); err != nil {
		return fmt.Errorf("invalid CNI DEL inputs: %w", err)
	}
	if strings.ContainsRune(containerID, '\x00') || strings.ContainsRune(netnsPath, '\x00') {
		return fmt.Errorf("CNI DEL input contains a NUL byte")
	}
	subnet, err := allocateSubnet(appID)
	if err != nil {
		return fmt.Errorf("allocating CNI DEL subnet: %w", err)
	}
	cfgJSON := buildBridgeCNIConfig(appID, subnet, false, false)

	cmd := exec.CommandContext(ctx, selfExePath)
	cmd.Args = []string{"bridge"} // argv0 the multiplexer dispatches on; see CNIAdd
	cmd.Dir = "/"                 // never resolve paths relative to an app-controlled working directory
	cmd.Stdin = strings.NewReader(cfgJSON)
	// Keep the pinned CNI multiplexer and minimal, explicit plugin environment.
	// The bridge plugin also needs the fixed system PATH for iptables.
	cmd.Env = []string{
		"PATH=" + CNIBinDir + cniSystemPathDirs,
		"CNI_COMMAND=DEL",
		"CNI_CONTAINERID=" + containerID,
		"CNI_NETNS=" + netnsPath,
		"CNI_IFNAME=eth0",
		"CNI_PATH=" + CNIBinDir,
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("CNI DEL for container %q: %w", containerID, err)
	}
	return nil
}
