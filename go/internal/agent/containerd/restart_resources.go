package containerd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	containerdclient "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/typeurl/v2"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"github.com/wendylabsinc/wendy/go/internal/agent/appcgroup"
	"github.com/wendylabsinc/wendy/go/internal/agent/avahibridge"
	"github.com/wendylabsinc/wendy/go/internal/agent/dbusproxy"
	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

const serialByIDPattern = "/dev/serial/by-id/*"

var (
	globSerialByID = filepath.Glob
	evalSerialPath = filepath.EvalSymlinks
	statSerialPath = func(path string) (major, minor int64, err error) {
		info, err := os.Lstat(path)
		if err != nil {
			return 0, 0, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return 0, 0, fmt.Errorf("%s is a symlink; want resolved device node", path)
		}
		var stat syscall.Stat_t
		if err := syscall.Stat(path, &stat); err != nil {
			return 0, 0, err
		}
		return int64(unix.Major(uint64(stat.Rdev))), int64(unix.Minor(uint64(stat.Rdev))), nil
	}
)

// grantDeviceAccessForStart opens the host nodes behind the app's device
// mounts to its group. A failure leaves the node to the host's own
// permissions, which may still admit the app, so it does not stop the start.
func (c *Client) grantDeviceAccessForStart(appName string, spec *specs.Spec) {
	if !slices.Contains(spec.Process.User.AdditionalGids, localoci.DeviceAccessGID) {
		return
	}
	for _, mount := range spec.Mounts {
		if !localoci.IsAppDevicePath(mount.Source) {
			continue
		}
		if err := localoci.GrantDeviceAccess(mount.Source); err != nil {
			c.logger.Warn("could not open a device to the app; it may be denied access",
				zap.String("app_name", appName), zap.String("device", mount.Source), zap.Error(err))
		}
	}
}

func (c *Client) ensureDBusProxyForStart(ctx context.Context, containerName string, mounts []specs.Mount, clientUID uint32) (bool, error) {
	for _, mount := range mounts {
		if mount.Destination != "/var/run/dbus" {
			continue
		}
		// An avahi-sourced bus mount belongs to ensureAvahiForStart, not
		// the Bluetooth proxy: both share destination /var/run/dbus (one
		// bus per container, enforced at create). Claiming it here wedges
		// every avahi container at start (B2 device proof 2026-09-29).
		if avahibridge.IsProxySocketDir(containerName, mount.Source) {
			return false, nil
		}
		expected := dbusproxy.SocketDir(containerName)
		if filepath.Clean(mount.Source) != expected {
			return false, fmt.Errorf("Bluetooth D-Bus mount source %q does not match scoped proxy %q", mount.Source, expected)
		}
		if c.proxyManager == nil {
			return false, fmt.Errorf("cannot start container %q: persisted Bluetooth mount requires xdg-dbus-proxy", containerName)
		}
		dir, err := c.proxyManager.Start(ctx, containerName, clientUID)
		if err != nil {
			return false, fmt.Errorf("recreating D-Bus proxy for %q: %w", containerName, err)
		}
		if filepath.Clean(dir) != expected {
			_ = c.proxyManager.Stop(containerName)
			return false, fmt.Errorf("D-Bus proxy for %q returned %q, want %q", containerName, dir, expected)
		}
		return true, nil
	}
	return false, nil
}

// ensureAvahiForStart recreates the avahi bus+proxy for a rebooted container
// whose persisted spec already mounts the avahi proxy directory. The daemon
// itself starts after CNI and before the application entrypoint is released.
func (c *Client) ensureAvahiForStart(ctx context.Context, containerName string, mounts []specs.Mount, clientUID uint32) (bool, error) {
	return c.ensureAvahiProxy(ctx, containerName, mounts, clientUID, true)
}

func (c *Client) ensureAvahiProxy(ctx context.Context, containerName string, mounts []specs.Mount, clientUID uint32, newTask bool) (bool, error) {
	for _, mount := range mounts {
		if mount.Destination != "/var/run/dbus" {
			continue
		}
		if !avahibridge.IsProxySocketDir(containerName, mount.Source) {
			continue
		}
		expected := filepath.Clean(mount.Source)
		if c.avahiManager == nil {
			return false, fmt.Errorf("avahi bridge unavailable for %q", containerName)
		}
		if err := c.avahiManager.RestoreProxySocketDir(containerName, expected); err != nil {
			return false, err
		}
		var dir string
		var err error
		if newTask {
			dir, err = c.avahiManager.PrepareForTask(ctx, containerName, clientUID)
		} else {
			// Boot recovery may reach a task whose normal start already owns
			// a healthy stack. Do not retire its active daemon or client bus.
			dir, err = c.avahiManager.Prepare(ctx, containerName, clientUID)
		}
		if err != nil {
			return false, fmt.Errorf("recreating avahi bridge for %q: %w", containerName, err)
		}
		if filepath.Clean(dir) != expected {
			_ = c.avahiManager.Stop(containerName)
			return false, fmt.Errorf("avahi bridge for %q returned %q, want %q", containerName, dir, expected)
		}
		return true, nil
	}
	return false, nil
}

// restoreRunningTaskResources serializes boot recovery with the concrete
// container's start/stop/delete transaction. The caller's boot snapshot may be
// stale by the time it gets here, so task status and spec are read under the
// same keyed lock that owns proxy preparation for a normal start.
func (c *Client) restoreRunningTaskResources(ctx context.Context, ctr containerdclient.Container) error {
	ctx = c.withNamespace(ctx)
	unlock := c.lockNetworkOperation(ctr.ID())
	defer unlock()

	labels, err := ctr.Labels(ctx)
	if err != nil {
		return fmt.Errorf("reading running container labels: %w", err)
	}
	if labels[labelKeyStoppedByUser] == "true" {
		return nil
	}
	appID := labels[labelKeyAppID]
	if err := appconfig.ValidateAppID(appID); err != nil {
		return fmt.Errorf("running container owner: %w", err)
	}
	c.mu.Lock()
	stopping := c.appStopping[appID]
	c.mu.Unlock()
	if stopping {
		return nil
	}
	task, err := ctr.Task(ctx, nil)
	if err != nil {
		return nil // stop/delete may have won the keyed lock after the snapshot
	}
	status, err := task.Status(ctx)
	if err != nil || status.Status != containerdclient.Running || task.Pid() == 0 {
		return nil
	}
	pid := task.Pid()
	spec, err := ctr.Spec(ctx)
	if err != nil {
		return fmt.Errorf("reading running container spec: %w", err)
	}
	if !runningTaskStillCurrent(ctx, ctr, pid) {
		return nil
	}
	if spec == nil || spec.Process == nil {
		return fmt.Errorf("missing running app identity for %q", ctr.ID())
	}
	c.warnIfOutsideAppMemoryBudget(ctr.ID(), pid)
	if _, err := c.ensureDBusProxyForStart(ctx, ctr.ID(), spec.Mounts, spec.Process.User.UID); err != nil {
		return err
	}
	prepared, err := c.ensureAvahiProxy(ctx, ctr.ID(), spec.Mounts, spec.Process.User.UID, false)
	if err != nil || !prepared {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			_ = c.avahiManager.StopPreservingMounts(ctr.ID())
		}
	}()
	// Natural task exit remains possible while private processes are starting.
	// Never launch the daemon for a stopped or replaced task. Managed lifecycle
	// replacement cannot interleave because the keyed lock spans cleanup too.
	if !runningTaskStillCurrent(ctx, ctr, pid) {
		return nil
	}
	if err := c.startAvahiForTask(ctx, ctr.ID(), pid); err != nil {
		return err
	}
	keep = runningTaskStillCurrent(ctx, ctr, pid)
	return nil
}

// readProcCgroup is replaced in tests.
var readProcCgroup = os.ReadFile

// warnIfOutsideAppMemoryBudget reads the task's live cgroup: a failed restart
// may have saved the new placement while the old task still runs. Without an
// applied budget there is nothing to move into, so it stays quiet.
func (c *Client) warnIfOutsideAppMemoryBudget(containerName string, pid uint32) {
	if st, ok := c.EnsureAppMemoryBudget(); !ok || !st.Limited {
		return
	}
	membership, err := readProcCgroup(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		c.logger.Warn("could not check whether a running app is in the app memory budget",
			zap.String("app_name", containerName), zap.Error(err))
		return
	}
	if !appcgroup.InBudget(string(membership)) {
		c.logger.Warn("running app is outside the app memory budget; restart the app to move it",
			zap.String("app_name", containerName))
	}
}

func runningTaskStillCurrent(ctx context.Context, ctr containerdclient.Container, pid uint32) bool {
	task, err := ctr.Task(ctx, nil)
	if err != nil || task.Pid() != pid {
		return false
	}
	status, err := task.Status(ctx)
	return err == nil && status.Status == containerdclient.Running
}

func (c *Client) restoreDBusProxyForRunningTask(
	ctx context.Context,
	containerName string,
	running bool,
	mounts []specs.Mount,
	clientUID uint32,
) (bool, error) {
	if !running {
		return false, nil
	}
	return c.ensureDBusProxyForStart(ctx, containerName, mounts, clientUID)
}

// captureSerialIdentities records stable by-id names at container creation.
// Missing by-id entries are left uncaptured: the exact tty mount continues to
// work while present, but it cannot distinguish a different physical device
// that later appears under the same tty name. A missing or incompatible node
// still fails clearly instead of broadening access beyond the declared class.
func captureSerialIdentities(entitlements []appconfig.Entitlement) map[string]string {
	paths, err := globSerialByID(serialByIDPattern)
	if err != nil || len(paths) == 0 {
		return nil
	}
	wanted := make(map[string]struct{})
	for _, entitlement := range entitlements {
		if entitlement.Type == appconfig.EntitlementSerial {
			wanted[entitlement.Device] = struct{}{}
		}
	}
	identities := make(map[string]string)
	for _, byIDPath := range paths {
		resolved, err := evalSerialPath(byIDPath)
		if err != nil {
			continue
		}
		device := filepath.Base(filepath.Clean(resolved))
		if _, ok := wanted[device]; !ok {
			continue
		}
		major, _, err := statSerialPath(resolved)
		wantMajor, ok := serialMajorForName(device)
		if err != nil || !ok || major != wantMajor {
			continue
		}
		identities[device] = filepath.Base(byIDPath)
	}
	if len(identities) == 0 {
		return nil
	}
	return identities
}

func decodeSerialIdentities(encoded string) (map[string]string, error) {
	if encoded == "" {
		return nil, nil
	}
	var identities map[string]string
	if err := json.Unmarshal([]byte(encoded), &identities); err != nil {
		return nil, err
	}
	return identities, nil
}

// refreshSerialMountsForStart keeps the container-visible tty path stable but
// re-resolves its host source and cgroup minor from the captured USB by-id name.
func refreshSerialMountsForStart(spec *specs.Spec, identities map[string]string) (bool, error) {
	changed := false
	for index := range spec.Mounts {
		mount := &spec.Mounts[index]
		device := filepath.Base(filepath.Clean(mount.Destination))
		wantMajor, isSerial := serialMajorForName(device)
		if !isSerial || filepath.Dir(filepath.Clean(mount.Destination)) != "/dev" {
			continue
		}

		identity := identities[device]
		if identity == "" {
			major, _, err := statSerialPath(mount.Source)
			if err != nil {
				return false, fmt.Errorf("serial mount %s is unavailable and has no stable by-id identity: %w", mount.Source, err)
			}
			if major != wantMajor {
				return false, fmt.Errorf("serial mount %s has major %d, want %d", mount.Source, major, wantMajor)
			}
			continue
		}
		if identity != filepath.Base(identity) || identity == "." || identity == string(filepath.Separator) {
			return false, fmt.Errorf("invalid serial by-id identity %q", identity)
		}
		byIDPath := filepath.Join(filepath.Dir(serialByIDPattern), identity)
		resolved, err := evalSerialPath(byIDPath)
		if err != nil {
			return false, fmt.Errorf("resolving serial identity %q: %w", identity, err)
		}
		resolved = filepath.Clean(resolved)
		if filepath.Dir(resolved) != "/dev" {
			return false, fmt.Errorf("serial identity %q resolved outside /dev: %s", identity, resolved)
		}
		resolvedDevice := filepath.Base(resolved)
		resolvedMajor, ok := serialMajorForName(resolvedDevice)
		if !ok || resolvedMajor != wantMajor {
			return false, fmt.Errorf("serial identity %q resolved to incompatible device %s", identity, resolved)
		}
		major, minor, err := statSerialPath(resolved)
		if err != nil {
			return false, fmt.Errorf("stat serial identity %q: %w", identity, err)
		}
		if major != wantMajor {
			return false, fmt.Errorf("serial identity %q has major %d, want %d", identity, major, wantMajor)
		}
		if mount.Source == resolved {
			continue
		}
		oldMinor, err := serialMinorFromName(filepath.Base(filepath.Clean(mount.Source)))
		if err != nil {
			return false, err
		}
		if err := replaceSerialCgroupMinor(spec, wantMajor, oldMinor, minor); err != nil {
			return false, err
		}
		mount.Source = resolved
		changed = true
	}
	return changed, nil
}

func serialMajorForName(device string) (int64, bool) {
	for prefix, major := range map[string]int64{"ttyACM": 166, "ttyUSB": 188} {
		if !strings.HasPrefix(device, prefix) {
			continue
		}
		if _, err := strconv.ParseUint(strings.TrimPrefix(device, prefix), 10, 32); err != nil {
			return 0, false
		}
		return major, true
	}
	return 0, false
}

func serialMinorFromName(device string) (int64, error) {
	for _, prefix := range []string{"ttyACM", "ttyUSB"} {
		if strings.HasPrefix(device, prefix) {
			minor, err := strconv.ParseInt(strings.TrimPrefix(device, prefix), 10, 64)
			if err != nil {
				return 0, fmt.Errorf("invalid serial device name %q", device)
			}
			return minor, nil
		}
	}
	return 0, fmt.Errorf("invalid serial device name %q", device)
}

func replaceSerialCgroupMinor(spec *specs.Spec, major, oldMinor, newMinor int64) error {
	if spec.Linux == nil || spec.Linux.Resources == nil {
		return errors.New("serial mount has no Linux cgroup device rules")
	}
	for index := range spec.Linux.Resources.Devices {
		rule := &spec.Linux.Resources.Devices[index]
		if rule.Allow && rule.Type == "c" && rule.Major != nil && rule.Minor != nil &&
			*rule.Major == major && *rule.Minor == oldMinor {
			minor := newMinor
			rule.Minor = &minor
			return nil
		}
	}
	return fmt.Errorf("serial cgroup rule %d:%d not found", major, oldMinor)
}

func withUpdatedContainerSpec(spec *specs.Spec) containerdclient.UpdateContainerOpts {
	return func(_ context.Context, _ *containerdclient.Client, container *containers.Container) error {
		encoded, err := typeurl.MarshalAnyToProto(spec)
		if err != nil {
			return err
		}
		container.Spec = encoded
		return nil
	}
}
