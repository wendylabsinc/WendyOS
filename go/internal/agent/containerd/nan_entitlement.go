package containerd

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/errdefs"
	"github.com/wendylabsinc/wendy/go/internal/agent/nancontrol"
	"github.com/wendylabsinc/wendy/go/internal/agent/nanproxy"
	"github.com/wendylabsinc/wendy/go/internal/agent/networkmanager"
	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"go.uber.org/zap"
)

// nanRelay is one app's running control-socket relay (package nanproxy) and
// the wpa_supplicant socket it was started against.
type nanRelay struct {
	proxy    io.Closer
	upstream os.FileInfo
}

// nanRelays holds the relay of every nan-entitled app this agent process has
// prepared. A relay lives in the agent, so after an agent restart a running
// app has none until StaleNANSocketContainers gets it restarted.
var nanRelays = struct {
	sync.Mutex
	byApp map[string]*nanRelay
}{byApp: make(map[string]*nanRelay)}

var nanProxyRootPath = "/run/wendy/nan-proxy"

// nanAppSocketDir is the host directory an app's filtered control socket is
// in, mounted read-only into its containers.
func nanAppSocketDir(appID string) string {
	return filepath.Join(nanProxyRootPath, nanAppNDI(appID))
}

// nanAppUpstreamDir holds the relay's own sockets towards wpa_supplicant. It
// sits beside the socket directory, outside what the container mounts.
func nanAppUpstreamDir(appID string) string {
	return nanAppSocketDir(appID) + ".upstream"
}

// setNANSocketOwner lets a non-root process in the app's container reach the
// socket through the group the nan entitlement adds. Behind a var because
// tests do not run as root.
var setNANSocketOwner = func(path string) error {
	if err := os.Chown(path, 0, int(localoci.NANControlGroupGID)); err != nil {
		return err
	}
	return os.Chmod(path, 0o660)
}

// ensureNANRelay starts the app's relay. One that is already running is kept,
// so a second service of the same app does not cut off the first, unless
// wpa_supplicant has replaced its socket since: that relay's sessions are gone
// with the old socket.
func ensureNANRelay(logger *zap.Logger, appID, ndi string) error {
	path := localoci.NANControlSocketHostPath
	upstream, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("nan entitlement requires %s: %w", path, err)
	}
	if upstream.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("nan entitlement: %s is not a Unix socket", path)
	}
	nanRelays.Lock()
	defer nanRelays.Unlock()
	if relay := nanRelays.byApp[appID]; relay != nil {
		if os.SameFile(relay.upstream, upstream) {
			return nil
		}
		_ = relay.proxy.Close()
		delete(nanRelays.byApp, appID)
	}
	socketDir := nanAppSocketDir(appID)
	if err := os.MkdirAll(socketDir, 0o755); err != nil {
		return fmt.Errorf("prepare NAN control socket directory: %w", err)
	}
	socket := filepath.Join(socketDir, filepath.Base(localoci.NANControlSocketContainerPath))
	proxy, err := nanproxy.Start(nanproxy.Config{
		SocketPath:  socket,
		ClientDir:   nanAppClientDir(appID),
		UpstreamDir: nanAppUpstreamDir(appID),
		Upstream:    path,
		NDI:         ndi,
		Logger:      logger,
	})
	if err != nil {
		return fmt.Errorf("start NAN control relay: %w", err)
	}
	if err := setNANSocketOwner(socket); err != nil {
		_ = proxy.Close()
		return fmt.Errorf("grant NAN control socket access: %w", err)
	}
	nanRelays.byApp[appID] = &nanRelay{proxy: proxy, upstream: upstream}
	return nil
}

func stopNANRelay(appID string) {
	nanRelays.Lock()
	relay := nanRelays.byApp[appID]
	delete(nanRelays.byApp, appID)
	nanRelays.Unlock()
	if relay != nil {
		_ = relay.proxy.Close()
	}
	_ = os.RemoveAll(nanAppSocketDir(appID))
	_ = os.RemoveAll(nanAppUpstreamDir(appID))
}

// nanRelayStale reports whether a running app has no relay, or one still
// attached to a socket wpa_supplicant has since replaced. Either way the
// sessions the app set up are gone, and a restart lets it set them up again.
func nanRelayStale(appID string, upstream os.FileInfo) bool {
	nanRelays.Lock()
	defer nanRelays.Unlock()
	relay := nanRelays.byApp[appID]
	return relay == nil || !os.SameFile(relay.upstream, upstream)
}

// StaleNANSocketContainers returns only running, NAN-entitled tasks whose
// control relay is gone (the agent restarted) or still points at a replaced
// supplicant socket. A missing host socket during supplicant restart is
// transient, so it never triggers a container restart. Confirmed stopped/missing tasks are also reconciled under
// their app lifecycle lock, covering tasks inherited after an agent restart.
func (c *Client) StaleNANSocketContainers(ctx context.Context) ([]string, error) {
	hostSocket, err := os.Stat(localoci.NANControlSocketHostPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if hostSocket.Mode()&os.ModeSocket == 0 {
		return nil, fmt.Errorf("NAN control path %s is not a socket", localoci.NANControlSocketHostPath)
	}
	ctx = c.withNamespace(ctx)
	ctrs, err := c.client.Containers(ctx, fmt.Sprintf("labels.%q", appconfig.EntitlementAnnotationKeyPrefix+appconfig.EntitlementNAN))
	if err != nil {
		return nil, err
	}
	var stale []string
	idleApps := make(map[string]bool)
	for _, ctr := range ctrs {
		labels, err := ctr.Labels(ctx)
		if err != nil || !hasNANEntitlement(parseEntitlementsFromAnnotations(labels)) ||
			appconfig.ValidateAppID(labels[labelKeyAppID]) != nil {
			continue
		}
		task, err := ctr.Task(ctx, nil)
		if err != nil {
			if errdefs.IsNotFound(err) {
				idleApps[labels[labelKeyAppID]] = true
			}
			continue
		}
		status, err := task.Status(ctx)
		if err == nil && status.Status == containerd.Stopped {
			idleApps[labels[labelKeyAppID]] = true
		}
		if err != nil || status.Status != containerd.Running || task.Pid() == 0 || labels[labelKeyStoppedByUser] == "true" {
			continue
		}
		if nanRelayStale(labels[labelKeyAppID], hostSocket) {
			stale = append(stale, ctr.ID())
		}
	}
	// Agent-only restarts inherit tasks without their original output watcher.
	// Recheck all sibling statuses under the lifecycle lock; this initial list
	// is merely a candidate and may already be stale after an automatic restart.
	for appID := range idleApps {
		if err := c.releaseNANIfIdle(ctx, appID); err != nil {
			c.logger.Warn("Could not reconcile stopped app NAN interface", zap.String("app_id", appID), zap.Error(err))
		}
	}
	// A final delete may have succeeded while restoring socket access failed.
	// Retry even when there is no longer a container record to reconcile.
	unlock, err := nancontrol.Lock(ctx)
	if err != nil {
		return stale, err
	}
	defer unlock()
	if err := restoreUnusedNANSocketAccess(); err != nil {
		c.logger.Warn("Could not restore idle NAN socket permissions", zap.Error(err))
	}
	return stale, nil
}

const nanHelperPath = "/usr/sbin/wendyos-nan"

var nanClientRootPath = "/var/lib/wendy/nan-clients"

// An app no longer opens wpa_supplicant's socket itself, so access to it is
// never widened now. What remains restores a grant an earlier agent left.
var restoreNANSocketAccess = nancontrol.RestoreSocketAccess

// App NDIs have their own names so an app never tears down the mesh provider's
// wnanndi0 or another app's data paths. Linux IFNAMSIZ limits names to 15 bytes.
func nanAppNDI(appID string) string {
	sum := sha256.Sum256([]byte(appID))
	return fmt.Sprintf("wa%x", sum[:6])
}

func nanAppClientDir(appID string) string {
	return filepath.Join(nanClientRootPath, nanAppNDI(appID))
}

// nanCreateLease owns only resources created while replacing/creating one
// container. If a later OCI, snapshot, or containerd step fails, release the
// app NDI when no NAN-entitled task still runs. A successful NewContainer owns
// the NDI until StopContainer or DeleteContainer. Validation owns no container,
// so it also releases newly prepared resources on success, preserving running
// siblings through the same idle check.
type nanCreateLease struct {
	client               *Client
	ctx                  context.Context
	appID                string
	attempted, committed bool
	validating           bool
}

func (l *nanCreateLease) finish(createErr *error) {
	if !l.attempted || l.committed || (*createErr == nil && !l.validating) {
		return
	}
	if err := l.client.releaseNANIfIdleLocked(l.ctx, l.appID); err != nil {
		*createErr = errors.Join(*createErr, fmt.Errorf("cleaning up failed NAN container create: %w", err))
	}
}

var runNANHelper = func(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, nanHelperPath, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %v: %w: %s", nanHelperPath, args, err, out)
	}
	return nil
}

var setNANLinkUp = func(ctx context.Context, ndi string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ip", "link", "set", "dev", ndi, "up")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("bring up NAN data interface %s: %w: %s", ndi, err, out)
	}
	return nil
}

// prepareNANEntitlement provisions radio infrastructure, not app sessions.
// The app alone owns its publish/subscribe handles and NDPs. `start` and
// `ndi-create` are idempotent; an already-running mesh or app session survives.
func prepareNANEntitlement(ctx context.Context, logger *zap.Logger, appID string) (string, error) {
	ndi := nanAppNDI(appID)
	unlock, err := nancontrol.Lock(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := ensureAppNDIUnmanaged(ctx); err != nil {
		return "", err
	}
	if err := runNANHelper(ctx, "start"); err != nil {
		return "", fmt.Errorf("nan entitlement requires host NAN support: %w", err)
	}
	if err := runNANHelper(ctx, "ndi-create", ndi); err != nil {
		return "", fmt.Errorf("prepare app NAN data interface: %w", err)
	}
	if err := setNANLinkUp(ctx, ndi); err != nil {
		return "", err
	}
	clientDir := nanAppClientDir(appID)
	if err := os.MkdirAll(clientDir, 0o770); err != nil {
		return "", fmt.Errorf("prepare NAN client socket directory: %w", err)
	}
	if err := os.Chown(clientDir, 0, int(localoci.NANControlGroupGID)); err != nil {
		return "", fmt.Errorf("grant NAN client directory group: %w", err)
	}
	if err := os.Chmod(clientDir, 0o770); err != nil {
		return "", fmt.Errorf("grant NAN client directory access: %w", err)
	}
	if err := ensureNANRelay(logger, appID, ndi); err != nil {
		return "", err
	}
	return ndi, nil
}

// NetworkManager must not run DHCP on an NDI or install a default route from
// it. Write the rules before creating the interface, just as the mesh provider
// does for wnanndi0. They cover the reserved wa<12 hex> app NDI namespace.
func ensureAppNDIUnmanaged(ctx context.Context) error {
	rules := []nanUnmanagedRule{
		{"/run/NetworkManager/conf.d/05-wendy-nan-app.conf", "# Wendy app NAN data interfaces\n[device-wendy-nan-app]\nmatch-device=interface-name:wa*\nmanaged=0\n"},
		{"/run/systemd/network/05-wendy-nan-app.network", "# Wendy app NAN data interfaces\n[Match]\nName=wa*\n[Link]\nUnmanaged=yes\n"},
	}
	return appNDIRules.ensure(ctx, rules, networkmanager.Reload)
}

// releaseNANEntitlement removes only the app's NDI. nan0 is intentionally
// retained: another app or the localmesh provider may still be using it.
func releaseNANEntitlement(ctx context.Context, appID string) error {
	unlock, err := nancontrol.Lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := runNANHelper(ctx, "ndi-remove", nanAppNDI(appID)); err != nil {
		return err
	}
	stopNANRelay(appID)
	if err := os.RemoveAll(nanAppClientDir(appID)); err != nil {
		return err
	}
	// Every successfully prepared app reserves this root-owned child directory
	// before granting socket access. Other apps' creates and releases share the
	// management lock, so the final-user check cannot race a fresh reservation.
	return restoreUnusedNANSocketAccess()
}

// Caller holds the management lock so another app cannot prepare a reservation
// between this inventory and the ownership-checked permission restoration.
func restoreUnusedNANSocketAccess() error {
	entries, err := os.ReadDir(nanClientRootPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(entries) == 0 {
		return restoreNANSocketAccess(localoci.NANControlSocketHostPath)
	}
	return nil
}

func hasNANEntitlement(entitlements []appconfig.Entitlement) bool {
	for _, ent := range entitlements {
		if ent.Type == appconfig.EntitlementNAN {
			return true
		}
	}
	return false
}

// releaseNANIfIdle is safe for one-service stops in a multi-service app and
// for delete-without-stop. The radio-wide nan0 is never stopped here.
// lockNANOperation uses a separate app-scoped key: service containers share
// one NDI. Acquire outside c.mu and after any container network-operation lock.
func (c *Client) lockNANOperation(appID string) func() {
	return c.lockNetworkOperation(":nan:" + appID)
}

func (c *Client) releaseNANIfIdle(ctx context.Context, appID string) error {
	unlock := c.lockNANOperation(appID)
	defer unlock()
	return c.releaseNANIfIdleLocked(ctx, appID)
}

// Caller holds the app NAN lock through truth check and interface removal.
func (c *Client) releaseNANIfIdleLocked(ctx context.Context, appID string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	ctrs, err := c.containersForApp(ctx, appID)
	if err != nil {
		return err
	}
	for _, ctr := range ctrs {
		labels, err := ctr.Labels(ctx)
		if err != nil {
			return err
		}
		if !hasNANEntitlement(parseEntitlementsFromAnnotations(labels)) {
			continue
		}
		task, err := ctr.Task(ctx, nil)
		if err != nil {
			if errdefs.IsNotFound(err) {
				continue // Stopped container has no live NDPs.
			}
			return err // Unknown task state: preserve the app NDI.
		}
		status, err := task.Status(ctx)
		if err != nil || status.Status != containerd.Stopped {
			return nil // Running, paused, created or unknown: preserve the app NDI.
		}
	}
	return releaseNANEntitlement(context.WithoutCancel(ctx), appID)
}

// A task exit may arrive after a replacement starts. The same app lock covers
// replacement preparation/start, so neither the generation check nor the
// all-siblings idle check can race deletion of a freshly prepared NDI.
// Run asynchronously: a graceful stop may be waiting for this task's IO drain.
func (c *Client) releaseNANAfterTaskExit(ctx context.Context, containerName, appID string, generation uint64) {
	if appID == "" || generation == 0 {
		return
	}
	unlock := c.lockNANOperation(appID)
	defer unlock()
	c.meshIngressMu.Lock()
	current := c.meshIngressRuns[containerName]
	c.meshIngressMu.Unlock()
	if current != 0 && current != generation {
		return
	}
	if err := c.releaseNANIfIdleLocked(ctx, appID); err != nil {
		c.logger.Warn("Could not remove exited app NAN data interface", zap.String("app_id", appID), zap.Error(err))
	}
}

func (l *nanCreateLease) finishStart() {
	if !l.attempted || l.committed {
		return
	}
	if err := l.client.releaseNANIfIdleLocked(l.ctx, l.appID); err != nil {
		l.client.logger.Warn("Could not clean up failed NAN start", zap.String("app_id", l.appID), zap.Error(err))
	}
}
