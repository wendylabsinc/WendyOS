package containerd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/wendylabsinc/wendy/go/internal/agent/trustedkeys"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	cgroupv1 "github.com/containerd/cgroups/v3/cgroup1/stats"
	cgroupv2 "github.com/containerd/cgroups/v3/cgroup2/stats"
	tasks "github.com/containerd/containerd/api/services/tasks/v1"
	"github.com/containerd/containerd/api/types"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/wendylabsinc/wendy/go/internal/agent/appcgroup"
	"github.com/wendylabsinc/wendy/go/internal/agent/avahibridge"
	"github.com/wendylabsinc/wendy/go/internal/agent/board"
	"github.com/wendylabsinc/wendy/go/internal/agent/cdi"
	"github.com/wendylabsinc/wendy/go/internal/agent/dbusproxy"
	"github.com/wendylabsinc/wendy/go/internal/agent/delivery"
	"github.com/wendylabsinc/wendy/go/internal/agent/hostnetwork"
	"github.com/wendylabsinc/wendy/go/internal/agent/logfields"
	"github.com/wendylabsinc/wendy/go/internal/agent/mesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshingress"
	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"github.com/wendylabsinc/wendy/go/internal/rtps"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/oomscore"
	"github.com/wendylabsinc/wendy/go/internal/shared/version"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

var errAppStopping = errors.New("app is currently being stopped")

var errHostShuttingDown = errors.New("host is shutting down")

// Compile-time check that *Client satisfies services.ContainerdClient.
var _ services.ContainerdClient = (*Client)(nil)

// DefaultAddress is the default containerd socket path on Linux.
const DefaultAddress = "/run/containerd/containerd.sock"

type AppSystemAPISocketProvider interface {
	Ensure(appID, serviceName string, capabilities []string) (string, error)
	Release(appID, serviceName string)
	ReleaseApp(appID string)
}

type AppDataSocketProvider interface {
	Ensure(appID, serviceName string) (string, error)
	Release(appID, serviceName string)
	ReleaseApp(appID string)
}

// restartSuppressor is the narrow capability the client needs from the
// container-restart monitor: pause automatic restarts for a container name
// while a replace or stop operation holds the handle, so the monitor's
// periodic tick cannot resurrect the task the client is mid-way through
// killing and deleting (see suppressRestarts). Declared here — rather than
// importing internal/agent/container, which would cycle back through
// internal/agent/services — so *container.ContainerMonitor satisfies it
// structurally; wired in from main.go via SetRestartSuppressor.
type restartSuppressor interface {
	// Suppress pauses restarts for containerName until the returned resume
	// func runs.
	Suppress(containerName string) func()
}

// dbusProxyManager is the narrow lifecycle surface containerd needs. Keeping
// it as an interface lets the reboot/start path be tested without launching a
// real xdg-dbus-proxy process.
type dbusProxyManager interface {
	Start(context.Context, string) (string, error)
	Stop(string) error
	StopAll()
}

// dbusProxyManagerOrNil converts the manager main.go passes, which is a nil
// *dbusproxy.Manager when xdg-dbus-proxy is not installed. Storing that pointer
// directly would yield a non-nil interface holding a nil pointer, which passes
// every c.proxyManager nil check and then panics in Stop/Start (WDY-3835).
func dbusProxyManagerOrNil(m *dbusproxy.Manager) dbusProxyManager {
	if m == nil {
		return nil
	}
	return m
}

type Client struct {
	appSecretOpener         services.AppSecretOpener
	deliverySource          delivery.Source
	client                  *containerd.Client
	logger                  *zap.Logger
	namespace               string
	mu                      sync.Mutex
	proxyManager            dbusProxyManager // nil if xdg-dbus-proxy is not available
	avahiManager            *avahibridge.Manager
	outputMu                sync.Mutex
	outputOwners            map[string]*taskOutputOwner
	recoveredOutput         map[string]*recoveredTaskOutput
	outputClosed            bool
	worldSocketProvider     AppWorldSocketProvider
	systemAPISocketProvider AppSystemAPISocketProvider
	dataSocketProvider      AppDataSocketProvider

	// cameraLoopbackProvider is the VideoService camera-loopback API (Task
	// C6), injected via SetCameraLoopbackProvider (camera_wiring.go). Nil is
	// a valid, common state — a build without the ipcam module, or before
	// main.go wires it in — and every camera-loopback call site tolerates it
	// as "camera sync unavailable, skip silently", mirroring
	// systemAPISocketProvider's nil-tolerant treatment above.
	cameraLoopbackProvider CameraLoopbackProvider

	// cameraShareProvider is the camera share manager, injected via
	// SetCameraShareProvider (camera_share_wiring.go). Nil means no sharing:
	// every share call is a no-op and camera apps get the real cameras.
	cameraShareProvider CameraShareProvider

	// appServices caches the services map for multi-service apps, keyed by appID.
	// Populated on CreateContainerWithProgress; used by resolveStopOrder.
	appServices map[string]map[string]*appconfig.ServiceConfig

	// primaryPIDs tracks the PID of the primary (namespace-owner) container
	// for each shared-namespace app group. Protected by mu.
	primaryPIDs map[string]uint32

	// appIsolation caches the isolation mode for each appID.
	// Populated on CreateContainerWithProgress; read by StartContainer.
	appIsolation map[string]string

	// warnedExposures dedups public-port exposure warnings, keyed by
	// exposureKey. Protected by mu. Rebuilt each probe so a vanished exposure
	// is pruned (and re-warned if it returns).
	warnedExposures map[string]struct{}

	// serviceIPs maps appID → serviceName → IP for isolated-mode apps.
	// Updated after each successful CNI ADD. Protected by mu.
	serviceIPs map[string]map[string]string

	// serviceIPsLoaded marks the apps whose serviceIPs this process has
	// completed from the IPAM store (loadServiceAddressesLocked). Protected by
	// mu.
	serviceIPsLoaded map[string]bool

	// preparedSnapshots holds a fresh, never-executed writable rootfs prepared
	// by PrepareImage while chunks are still arriving. CreateContainer consumes
	// it exactly once. It is guarded separately from mu because image preparation
	// intentionally overlaps deployment work.
	preparedSnapshotsMu sync.Mutex
	preparedSnapshots   map[string]*preparedSnapshot

	// networkSandboxes owns CNI-configured namespace bind mounts retained
	// across task restart and compatible container replacement. It has a
	// separate mutex because CNI work deliberately runs after c.mu is released.
	networkSandboxesMu sync.Mutex
	networkSandboxes   map[string]*networkSandbox
	networkOpsMu       sync.Mutex
	networkOps         map[string]*networkOperation

	// appStopping tracks appIDs that are currently being stopped or deleted.
	// Set before releasing c.mu in StopContainer/DeleteContainer; cleared in the
	// cleanup phase. Checked by create/start paths to reject concurrent lifecycle races
	// (SOC2-CC6, NIST-AC-3, ISO27001-A.8).
	appStopping map[string]bool

	// hostShutdown is set when StopTasksForHostShutdown begins and never
	// cleared: the host is powering off, so start paths refuse to create a task
	// and the exits that stop causes are not recorded.
	hostShutdown atomic.Bool

	// ros2ExecRefs counts active ExecROS2 calls per sidecar name. Protected by mu.
	// Teardown paths check this before SIGKILLing a sidecar (WDY-1702 H5).
	ros2ExecRefs map[string]int

	// Standalone inspectors share image preparation across request lifetimes.
	ros2ImagePreparation ros2ImagePreparation

	// chunkIndex maps CDC chunk hashes to byte ranges in uncompressed layer
	// blobs (Model B). staging holds chunks received this session until the
	// following AssembleLayerFromChunks consumes them.
	chunkIndex *ChunkIndex
	staging    *staging
	// chunkActivity and chunkSweepMu keep maintenance from sweeping staged
	// chunks a deploy relies on; see chunkmaint.go.
	chunkActivity chunkActivity
	chunkSweepMu  sync.RWMutex

	// snapshotter is the containerd snapshotter to use for new snapshots.
	// Defaults to "overlayfs" when supported; falls back to "native" on kernels
	// that do not support overlay mounts (e.g. nested container environments).
	snapshotter string

	// meshDNS is the shared mesh DNS service, injected once at agent startup
	// via SetMeshDNS. nil when mesh DNS is unavailable (e.g. build without
	// the mesh feature, or startup failed to bind); mesh_wiring.go treats a
	// nil meshDNS as "DNS best-effort unavailable" and skips it without
	// failing container start — VIP literals still work without it.
	// Interface-typed (meshDNSService, mesh_wiring.go) so tests can inject a
	// recording fake and assert the Ensure/Release pairing invariant.
	meshDNS meshDNSService

	// meshDNSHeld tracks, per containerd container ID, whether that container
	// successfully acquired a DNS-listener reference (ensureMeshDNS). It is
	// the guard that keeps Ensure/Release balanced when sibling services
	// share one gateway listener and when a container is torn down twice
	// (stopOne then deleteOne). Guarded by meshMu, NOT c.mu: deleteOne runs
	// with c.mu already held by DeleteContainer, so touching this map under
	// c.mu would deadlock there, while stopOne runs without c.mu held.
	meshMu      sync.Mutex
	meshDNSHeld map[string]bool
	internetDNS map[string]func()

	// meshIngress is shared with the local mesh session server. Only ports
	// successfully forwarded for running isolated mesh containers are claimed.
	// meshIngressMu serializes the check, iptables update, and claim so two
	// concurrent starts cannot publish the same host port.
	meshIngress   *meshingress.Registry
	sketches      SketchOwnership
	meshMDNS      meshMDNSService
	meshIngressMu sync.Mutex
	// A task-exit callback may arrive after a restart has published the same
	// container ID again. Run generations keep that late callback from
	// revoking the new task's ingress.
	meshIngressNext     uint64
	meshIngressRuns     map[string]uint64
	meshIngressStop     chan struct{}
	meshIngressStopOnce sync.Once

	// restartMonitor lets replace/stop pause the restart monitor's tick for
	// the container they are tearing down (see suppressRestarts). nil when
	// containerd came up without a monitor being wired in (e.g. many unit
	// tests construct a bare *Client) — suppressRestarts no-ops in that case,
	// same nil-tolerant treatment as meshDNS above.
	restartMonitor restartSuppressor

	// appMemoryBudget configures the shared app cgroup; nil means no budget
	// work. appMemoryBudgetLogged is the state last logged.
	appMemoryBudget       func() appcgroup.Status
	appMemoryBudgetMu     sync.Mutex
	appMemoryBudgetLogged string

	// freeBytes and forceGC are test seams for PruneCache's free-space
	// measurement and forced-GC pass. NewClient defaults them to
	// filesystemFreeBytes and forceContainerdGC (via c.client.LeasesService());
	// tests that construct a bare *Client and call PruneCache must set both.
	freeBytes func(path string) (uint64, bool)
	forceGC   func(ctx context.Context) error
}

// SetMeshMDNSManager wires per-app mDNS only after the app's isolated CNI
// network and authorized host ingress are ready.
func (c *Client) SetMeshMDNSManager(manager meshMDNSService) {
	c.meshMDNS = manager
}

// SetRestartSuppressor injects the container-restart monitor's suppression
// handle. Called once from main.go at agent startup, after the monitor is
// constructed (the monitor itself is constructed from the client, so this
// necessarily wires in after SetMeshDNS/SetAppSystemAPISocketProvider). Not
// protected by c.mu: set once during single-threaded startup before the
// Client is exposed to concurrent callers, mirroring SetMeshDNS.
func (c *Client) SetRestartSuppressor(s restartSuppressor) {
	c.restartMonitor = s
}

// suppressRestarts pauses the restart monitor for containerName for the
// duration of the caller's replace/stop operation. Returns a no-op resume
// func when no monitor is wired (containerd came up without one, or a unit
// test constructed a bare *Client), so callers can unconditionally
// `defer resume()` without a nil check.
func (c *Client) suppressRestarts(containerName string) func() {
	if c.restartMonitor == nil {
		return func() {}
	}
	return c.restartMonitor.Suppress(containerName)
}

// SetMeshDNS injects the shared mesh DNS server used by applyMeshEgress and
// teardownMeshEgress to manage per-gateway listeners. Called once from
// main.go at agent startup, before any containers start. Not protected by
// c.mu: it is set once during single-threaded startup before the Client is
// exposed to concurrent callers. A nil server is ignored so the field stays
// a nil interface (a non-nil interface wrapping a nil *mesh.DNSServer would
// defeat the `c.meshDNS == nil` availability checks in mesh_wiring.go).
func (c *Client) SetMeshDNS(d *mesh.DNSServer) {
	if d == nil {
		return
	}
	c.meshDNS = d
}

// SetMeshIngressRegistry shares the fail-closed host-port authorization table
// with the local mesh session server. Wire it before starting containers.
func (c *Client) SetMeshIngressRegistry(r *meshingress.Registry) {
	c.meshIngress = r
}

// SetAppSystemAPISocketProvider injects the manager for private app System API sockets.
func (c *Client) SetAppSystemAPISocketProvider(provider AppSystemAPISocketProvider) {
	c.systemAPISocketProvider = provider
}

func (c *Client) SetAppDataSocketProvider(provider AppDataSocketProvider) {
	c.dataSocketProvider = provider
}

type appSystemAPIOwner struct {
	appID       string
	serviceName string
}

func appSystemAPIOwnersFromLabels(labelSets []map[string]string) []appSystemAPIOwner {
	owners := make([]appSystemAPIOwner, 0, len(labelSets))
	for _, labels := range labelSets {
		appID := labels[labelKeyAppID]
		serviceName := labels[labelKeyServiceName]
		if appconfig.ValidateAppID(appID) != nil || (serviceName != "" && appconfig.ValidateServiceName(serviceName) != nil) {
			continue
		}
		if entitlementsContain(parseEntitlementsFromAnnotations(labels), appconfig.EntitlementNotifications) {
			owners = append(owners, appSystemAPIOwner{appID: appID, serviceName: serviceName})
		}
	}
	return owners
}

// RestoreAppSystemAPISockets reconstructs listeners and ownership from trusted,
// persisted container metadata after an Agent restart. Stopped containers count
// too because they retain the socket directory mount and may be started later.
func (c *Client) RestoreAppSystemAPISockets(ctx context.Context) {
	if c.systemAPISocketProvider == nil && c.dataSocketProvider == nil && c.worldSocketProvider == nil {
		return
	}
	ctx = c.withNamespace(ctx)
	ctrs, err := c.client.Containers(ctx, fmt.Sprintf("labels.%q", labelKeyAppID))
	if err != nil {
		c.logger.Warn("restore app System API sockets: listing containers failed", zap.Error(err))
		return
	}
	labelSets := make([]map[string]string, 0, len(ctrs))
	for _, ctr := range ctrs {
		info, err := ctr.Info(ctx)
		if err != nil {
			c.logger.Warn("restore app System API socket: reading container failed", zap.String("id", ctr.ID()), zap.Error(err))
			continue
		}
		labelSets = append(labelSets, info.Labels)
		if c.dataSocketProvider != nil {
			if err := restoreDataSockets(c.dataSocketProvider, info); err != nil {
				c.logger.Warn("restore app data socket failed", zap.String(logfields.AppID, info.Labels[labelKeyAppID]), zap.Error(err))
			}
		}
	}
	for _, owner := range appSystemAPIOwnersFromLabels(labelSets) {
		if c.systemAPISocketProvider != nil {
			if _, err := c.systemAPISocketProvider.Ensure(owner.appID, owner.serviceName, []string{services.SystemAPICapabilityNotifications}); err != nil {
				c.logger.Warn("restore app System API socket failed", zap.String(logfields.AppID, owner.appID), zap.Error(err))
			}
		}
	}
	for _, labels := range labelSets {
		appID, serviceName := labels[labelKeyAppID], labels[labelKeyServiceName]
		entitlements := parseEntitlementsFromAnnotations(labels)
		if c.dataSocketProvider != nil && entitlementsContain(entitlements, appconfig.EntitlementEpisodeWrite) {
			if _, err := ensureDataSockets(c.dataSocketProvider, appID, serviceName, entitlements); err != nil {
				c.logger.Warn("restore app data socket failed", zap.String(logfields.AppID, appID), zap.Error(err))
			}
		}
	}
	for _, labels := range labelSets {
		if err := c.validateWorldMount(labels); err != nil {
			c.logger.Warn("World socket not restored; redeploy required", zap.String(logfields.AppID, labels[labelKeyAppID]), zap.Error(err))
		}
	}
	c.sweepOrphanedSocketRoots(appIDsFromLabels(labelSets))
}

// appSocketSweeper is the optional capability of a socket provider to discard
// directories that belong to no app. It is an interface of its own, rather than
// a method on the provider interfaces, so a provider that cannot sweep stays
// usable unchanged.
type appSocketSweeper interface {
	SweepOrphanedRoots(activeAppIDs []string)
}

// sweepOrphanedSocketRoots discards socket directories left behind by apps that
// no longer have any container.
//
// A directory is named by a hash of the app identity, and the only record of
// that identity is the container's own label. Delete the last container of an
// app and the identity is gone with it, so nothing afterwards can work out
// which directory belonged to it: the one-service app deleted by service name
// leaves a directory that no Release call could ever name. Restore is the point
// where the live set is known exactly, so it is where a directory outside that
// set is provably an orphan.
func (c *Client) sweepOrphanedSocketRoots(activeAppIDs []string) {
	// A nil provider is a nil interface, which fails the assertion, so no
	// separate nil check is needed.
	if sweeper, ok := c.systemAPISocketProvider.(appSocketSweeper); ok {
		sweeper.SweepOrphanedRoots(activeAppIDs)
	}
	if sweeper, ok := c.dataSocketProvider.(appSocketSweeper); ok {
		sweeper.SweepOrphanedRoots(activeAppIDs)
	}
}

// appIDsFromLabels lists the distinct, valid app identities present in a set of
// container label maps. Labels are external state, so each identity is
// re-validated before it is treated as one (SOC2-CC6, NIST-SI-10): an
// unvalidated value here would decide which socket directories survive a sweep.
func appIDsFromLabels(labelSets []map[string]string) []string {
	seen := make(map[string]struct{}, len(labelSets))
	out := make([]string, 0, len(labelSets))
	for _, labels := range labelSets {
		appID := labels[labelKeyAppID]
		if appID == "" {
			continue
		}
		if err := appconfig.ValidateAppID(appID); err != nil {
			continue
		}
		if _, ok := seen[appID]; ok {
			continue
		}
		seen[appID] = struct{}{}
		out = append(out, appID)
	}
	return out
}

func NewClient(logger *zap.Logger, address string, proxyMgr *dbusproxy.Manager) (*Client, error) {
	if address == "" {
		address = DefaultAddress
	}

	c, err := containerd.New(address)
	if err != nil {
		return nil, fmt.Errorf("connecting to containerd at %s: %w", address, err)
	}

	idx, err := OpenChunkIndex(defaultChunkIndexPath, legacyChunkIndexPath, logger)
	if err != nil {
		// Chunk dedup is an optimization. A device whose /var/lib/wendy cannot
		// hold the index (full or read-only) must still run, stop and delete
		// apps — deleting them is how a full disk gets space back.
		logger.Warn("Chunk index unavailable; chunk-diff deploys will re-send every chunk", zap.Error(err))
		idx = &ChunkIndex{}
	}

	snapshotter := probeSnapshotter(logger)

	cl := &Client{
		client:            c,
		logger:            logger,
		namespace:         "default",
		proxyManager:      dbusProxyManagerOrNil(proxyMgr),
		avahiManager:      avahibridge.NewManager(logger),
		appServices:       make(map[string]map[string]*appconfig.ServiceConfig),
		primaryPIDs:       make(map[string]uint32),
		appIsolation:      make(map[string]string),
		warnedExposures:   make(map[string]struct{}),
		serviceIPs:        make(map[string]map[string]string),
		preparedSnapshots: make(map[string]*preparedSnapshot),
		networkSandboxes:  make(map[string]*networkSandbox),
		networkOps:        make(map[string]*networkOperation),
		appStopping:       make(map[string]bool),
		ros2ExecRefs:      make(map[string]int),
		meshIngressStop:   make(chan struct{}),
		chunkIndex:        idx,
		staging:           newStaging(defaultChunkStagingDir),
		snapshotter:       snapshotter,
	}
	cl.freeBytes = filesystemFreeBytes
	cl.forceGC = func(ctx context.Context) error {
		return forceContainerdGC(ctx, cl.client.LeasesService())
	}
	secretCtx, secretCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := cl.recoverAppSecretMounts(secretCtx); err != nil {
		logger.Warn("Could not recover all app secret mounts", zap.Error(err))
	}
	secretCancel()
	return cl, nil
}

// probeSnapshotter returns "overlayfs" if the kernel supports overlay mounts,
// otherwise "native". Implemented in client_linux.go (Linux) and
// client_other.go (always "native" on non-Linux platforms).

// Close releases the underlying containerd client connection and stops all
// D-Bus proxy processes.
func (c *Client) Close() error {
	if !c.ros2ImagePreparation.close() {
		c.logger.Warn("ROS 2 inspector image preparation did not stop in time",
			zap.Duration("waited", ros2ImageShutdownTimeout))
	}
	c.closeRecoveredTaskOutput()
	c.meshIngressStopOnce.Do(func() {
		if c.meshIngressStop != nil {
			close(c.meshIngressStop)
		}
	})
	c.meshMu.Lock()
	listeners := c.internetDNS
	c.internetDNS = nil
	c.meshMu.Unlock()
	for _, stop := range listeners {
		stop()
	}
	c.discardAllPreparedSnapshots()
	// Do not tear down retained network sandboxes here. Closing an agent client
	// does not stop its containerd tasks; their nsfs bind mounts and CNI state
	// must survive an agent restart so the next client can validate and adopt
	// them. Explicit stop/delete paths remain the lifecycle boundary.
	if c.proxyManager != nil {
		c.proxyManager.StopAll()
	}
	if c.avahiManager != nil {
		c.avahiManager.Close()
	}
	if c.chunkIndex != nil {
		if err := c.chunkIndex.Close(); err != nil {
			c.logger.Warn("Closing chunk index failed", zap.Error(err))
		}
	}
	return c.client.Close()
}

func (c *Client) withNamespace(ctx context.Context) context.Context {
	return namespaces.WithNamespace(ctx, c.namespace)
}

// setPrimaryPID records the PID of the primary container for appID.
// Caller must hold c.mu.
func (c *Client) setPrimaryPID(appID string, pid uint32) {
	if c.primaryPIDs == nil {
		c.primaryPIDs = make(map[string]uint32)
	}
	c.primaryPIDs[appID] = pid
}

// getPrimaryPID returns the PID of the primary container, if known.
// Caller must hold c.mu.
func (c *Client) getPrimaryPID(appID string) (uint32, bool) {
	pid, ok := c.primaryPIDs[appID]
	return pid, ok
}

// runningPrimary returns the container whose running task has pid in
// one of appID's containers. Used to detect stale primaryPIDs entries left
// behind when a primary exits or is redeployed without a group stop. ctx must
// already carry the containerd namespace; caller must hold c.mu.
func (c *Client) runningPrimary(ctx context.Context, appID string, pid uint32) containerd.Container {
	ctrs, err := c.containersForApp(ctx, appID)
	if err != nil {
		return nil
	}
	for _, ctr := range ctrs {
		task, terr := ctr.Task(ctx, nil)
		if terr != nil {
			continue
		}
		if st, serr := task.Status(ctx); serr != nil || st.Status != containerd.Running {
			continue
		}
		if task.Pid() == pid {
			return ctr
		}
	}
	return nil
}

// sharedPrimary finds the live namespace owner, including after an agent
// restart when the PID cache is empty. The owner creates its UTS namespace;
// secondaries always join it. Exclude the service that is being replaced.
func (c *Client) sharedPrimary(ctx context.Context, appID, exclude string) (containerd.Container, uint32, error) {
	ctrs, err := c.containersForApp(ctx, appID)
	if err != nil {
		return nil, 0, err
	}
	var primary containerd.Container
	var pid uint32
	for _, ctr := range ctrs {
		if ctr.ID() == exclude {
			continue
		}
		labels, err := ctr.Labels(ctx)
		if err != nil {
			return nil, 0, err
		}
		if !appconfig.IsSharedNamespaceIsolation(labels[labelKeyIsolation]) || labels[labelSharedVirtualNetwork] == "true" {
			continue
		}
		task, err := ctr.Task(ctx, nil)
		if errdefs.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		st, err := task.Status(ctx)
		if errdefs.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		if st.Status != containerd.Running {
			continue
		}
		spec, err := ctr.Spec(ctx)
		if err != nil {
			return nil, 0, err
		}
		if spec == nil || spec.Linux == nil {
			return nil, 0, fmt.Errorf("missing Linux namespace configuration for %q", ctr.ID())
		}
		secondary := false
		for _, ns := range spec.Linux.Namespaces {
			if ns.Type == "uts" && ns.Path != "" {
				secondary = true
				break
			}
		}
		if secondary {
			continue
		}
		if primary != nil {
			return nil, 0, fmt.Errorf("app %q has multiple running namespace owners; restart the app group", appID)
		}
		primary, pid = ctr, task.Pid()
	}
	return primary, pid, nil
}

// clearPrimaryPID removes the primary PID entry when the app group stops.
// Caller must hold c.mu.
func (c *Client) clearPrimaryPID(appID string) {
	delete(c.primaryPIDs, appID)
}

// getIsolation returns the cached isolation mode for appID. Caller must hold c.mu.
func (c *Client) getIsolation(appID string) string {
	return c.appIsolation[appID]
}

// hydrateIsolation warms c.appIsolation[appID] from a persisted container
// label (labelKeyIsolation) when the in-memory cache has no value for appID
// yet. This repopulates the cache after an agent restart or device reboot,
// when c.appIsolation starts out empty even though isolated containers were
// created (and labelled) in a previous process lifetime. It is idempotent and
// safe to call repeatedly: once a value is set — whether by
// CreateContainerWithProgress or a prior hydrate — it is never overwritten,
// so a live create-time value always wins over a (necessarily identical,
// since the label was written at create time) rehydrated one.
//
// Acquires c.mu; callers that already hold c.mu must use
// hydrateIsolationLocked instead.
func (c *Client) hydrateIsolation(appID string, labels map[string]string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hydrateIsolationLocked(appID, labels)
}

// hydrateIsolationLocked is the lock-free core of hydrateIsolation. Caller
// must hold c.mu.
func (c *Client) hydrateIsolationLocked(appID string, labels map[string]string) {
	if appID == "" {
		return
	}
	if c.appIsolation == nil {
		c.appIsolation = make(map[string]string)
	}
	if _, loaded := c.appIsolation[appID]; loaded {
		return // already set (live create or earlier hydrate) — never override
	}
	c.appIsolation[appID] = labels[labelKeyIsolation]
}

// recordServiceIP stores the CNI-assigned IP for a service. Caller must hold c.mu.
func (c *Client) recordServiceIP(appID, serviceName, ip string) {
	if c.serviceIPs == nil {
		c.serviceIPs = make(map[string]map[string]string)
	}
	if c.serviceIPs[appID] == nil {
		c.serviceIPs[appID] = make(map[string]string)
	}
	c.serviceIPs[appID][serviceName] = ip
}

// rebuildCachesFromLabels reconstructs the appIsolation and appServices caches
// from a list of per-container label maps. Pure (no containerd calls, no lock)
// so it is unit-testable without a live containerd, mirroring the
// containerd-free split used for mesh resolv.conf recreation. A container with
// no appID label is skipped; a blank isolation label yields no isolation entry
// (non-isolated, the default). Only DependsOn is reconstructed for services —
// it is the sole ServiceConfig field read after create (len + ServiceTopoOrder).
func rebuildCachesFromLabels(containerLabels []map[string]string) (
	isolation map[string]string,
	servicesByApp map[string]map[string]*appconfig.ServiceConfig,
) {
	isolation = make(map[string]string)
	servicesByApp = make(map[string]map[string]*appconfig.ServiceConfig)
	for _, labels := range containerLabels {
		appID := labels[labelKeyAppID]
		if appID == "" {
			continue
		}
		if iso := labels[labelKeyIsolation]; iso != "" {
			isolation[appID] = iso
		}
		if svc := labels[labelKeyServiceName]; svc != "" {
			if servicesByApp[appID] == nil {
				servicesByApp[appID] = make(map[string]*appconfig.ServiceConfig)
			}
			servicesByApp[appID][svc] = &appconfig.ServiceConfig{
				DependsOn: parseDependsOn(labels[labelKeyDependsOn]),
			}
		}
	}
	return isolation, servicesByApp
}

// RebuildAppStateCaches repopulates the appIsolation and appServices caches
// from persisted container labels. The maps are otherwise written only at
// container-create time, so after an agent restart (reboot) they start empty
// and StartContainer skips isolated-container wiring (CNI, /etc/hosts, mesh
// egress). Best-effort: any failure logs and returns without blocking boot
// recovery. Idempotent — fills only entries not already present; a
// concurrently-created live entry always wins.
func (c *Client) RebuildAppStateCaches(ctx context.Context) {
	c.reconcileLANReplyGuards(ctx)
	ctx = c.withNamespace(ctx)
	ctrs, err := c.client.Containers(ctx, fmt.Sprintf("labels.%q", labelKeyAppID))
	if err != nil {
		c.logger.Warn("rebuild app-state caches: listing containers failed", zap.Error(err))
		return
	}

	// Read labels outside the lock — Info() is containerd I/O.
	labelSets := make([]map[string]string, 0, len(ctrs))
	for _, ctr := range ctrs {
		info, infoErr := ctr.Info(ctx)
		if infoErr != nil {
			c.logger.Warn("rebuild app-state caches: reading container info failed",
				zap.String("id", ctr.ID()), zap.Error(infoErr))
			continue
		}
		labelSets = append(labelSets, info.Labels)
	}

	isolation, servicesByApp := rebuildCachesFromLabels(labelSets)

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.appIsolation == nil {
		c.appIsolation = make(map[string]string)
	}
	for appID, iso := range isolation {
		if _, ok := c.appIsolation[appID]; !ok {
			c.appIsolation[appID] = iso
		}
	}
	if c.appServices == nil {
		c.appServices = make(map[string]map[string]*appconfig.ServiceConfig)
	}
	for appID, svcs := range servicesByApp {
		if _, ok := c.appServices[appID]; !ok {
			c.appServices[appID] = svcs
		}
	}
	// A service that exited while the agent was down is still in its app's
	// hosts file, and nothing else would ever take it out.
	for appID, iso := range isolation {
		if iso == "isolated" {
			c.syncServiceHostsLocked(ctx, appID)
		}
	}
	c.logger.Info("Rebuilt app-state caches from labels",
		zap.Int("apps_isolation", len(isolation)), zap.Int("apps_services", len(servicesByApp)))
}

// WarnPubliclyExposedPorts scans running host-network apps and logs a WARN for
// each newly-observed publicly-bound listening port, so operators notice a
// service exposed on the device's real interfaces. Best-effort: any failure
// logs and returns without affecting the caller. Deduped per
// (appID, protocol, port, address); a vanished exposure is pruned so it warns
// again if it reappears.
func (c *Client) WarnPubliclyExposedPorts(ctx context.Context) {
	ctx = c.withNamespace(ctx)
	ctrs, err := c.client.Containers(ctx, fmt.Sprintf("labels.%q", labelKeyAppID))
	if err != nil {
		c.logger.Warn("port-exposure probe: listing containers failed", zap.Error(err))
		return
	}

	// Gather unique host-network appIDs among running containers (outside the lock).
	hostNetApps := make(map[string]struct{})
	for _, ctr := range ctrs {
		if !c.containerIsRunning(ctx, ctr) {
			continue
		}
		info, infoErr := ctr.Info(ctx)
		if infoErr != nil {
			c.logger.Warn("port-exposure probe: reading container info failed",
				zap.String("id", ctr.ID()), zap.Error(infoErr))
			continue
		}
		appID := info.Labels[labelKeyAppID]
		if appID == "" {
			continue
		}
		if entitlementsUseHostNetwork(parseEntitlementsFromAnnotations(info.Labels)) {
			hostNetApps[appID] = struct{}{}
		}
	}

	// Read each host-network app's listening ports (outside the lock).
	portsByApp := make(map[string][]*agentpb.PortEntry, len(hostNetApps))
	for appID := range hostNetApps {
		ports, portErr := c.GetListeningPorts(ctx, appID)
		if portErr != nil {
			c.logger.Warn("port-exposure probe: reading listening ports failed",
				zap.String(logfields.AppID, appID), zap.Error(portErr))
			continue
		}
		portsByApp[appID] = ports
	}

	current := collectExposures(portsByApp)

	c.mu.Lock()
	defer c.mu.Unlock()
	next := make(map[string]struct{}, len(current))
	for key, e := range current {
		next[key] = struct{}{}
		if _, warned := c.warnedExposures[key]; warned {
			continue
		}
		c.logger.Warn("app is listening on a publicly reachable address; the port is exposed on the device's network (network mode: host). For private cross-device access, use a \"virtual\" network entitlement.",
			zap.String(logfields.AppID, e.appID),
			zap.String("protocol", e.protocol),
			zap.Uint32("port", e.port),
			zap.String("bind_address", e.address))
	}
	c.warnedExposures = next
}

// isPubliclyBoundAddress reports whether a listening socket's bind address is
// reachable from outside the host — a wildcard (0.0.0.0 / ::) or a specific
// non-loopback interface address. Loopback (127.0.0.0/8, ::1) is private; an
// empty or unparseable address is treated as not-public (we only warn on a
// definite exposure).
func isPubliclyBoundAddress(addr string) bool {
	a, err := netip.ParseAddr(addr)
	if err != nil {
		return false
	}
	return !a.IsLoopback()
}

// exposedPort identifies one publicly-bound listening socket of an app, used as
// the dedup unit for exposure warnings.
type exposedPort struct {
	appID    string
	protocol string
	port     uint32
	address  string
}

// exposureKey is the stable dedup key for an exposedPort.
func exposureKey(e exposedPort) string {
	return fmt.Sprintf("%s|%s|%d|%s", e.appID, e.protocol, e.port, e.address)
}

// collectExposures returns the publicly-bound listening sockets across the given
// host-network apps, keyed by exposureKey. Pure (no containerd, no lock) so it
// is unit-testable; the caller supplies each host-network app's listening ports.
func collectExposures(portsByApp map[string][]*agentpb.PortEntry) map[string]exposedPort {
	out := make(map[string]exposedPort)
	for appID, ports := range portsByApp {
		for _, p := range ports {
			if !isPubliclyBoundAddress(p.Address) {
				continue
			}
			e := exposedPort{appID: appID, protocol: p.Protocol, port: p.Port, address: p.Address}
			out[exposureKey(e)] = e
		}
	}
	return out
}

// ListLayers walks the content store and returns metadata for all layer blobs.
func (c *Client) ListLayers(ctx context.Context) ([]*agentpb.LayerHeader, error) {
	ctx = c.withNamespace(ctx)
	cs := c.client.ContentStore()

	var layers []*agentpb.LayerHeader
	err := cs.Walk(ctx, func(info content.Info) error {
		// Include blobs that are tagged as wendy layers or have a layer media type.
		if info.Labels[labelKeyWendyLayer] == "true" || isLayerDigest(info) {
			layers = append(layers, &agentpb.LayerHeader{
				Digest: info.Digest.String(),
				Size:   info.Size,
			})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walking content store: %w", err)
	}

	return layers, nil
}

// isLayerDigest checks if a content info entry looks like a layer by inspecting
// its labels for known layer media type indicators.
func isLayerDigest(info content.Info) bool {
	for k, v := range info.Labels {
		if strings.HasPrefix(k, "containerd.io/distribution.source") {
			_ = v
			continue
		}
		// Labels set by image handlers for layer children include media type info.
		if strings.Contains(v, "diff.tar") || strings.Contains(v, "layer") {
			return true
		}
	}
	return false
}

func (c *Client) WriteLayer(ctx context.Context, dgst string, reader io.Reader, size int64) error {
	ctx = c.withNamespace(ctx)
	cs := c.client.ContentStore()

	expected, err := digest.Parse(dgst)
	if err != nil {
		return fmt.Errorf("parsing digest %q: %w", dgst, err)
	}

	labels := map[string]string{
		labelKeyGCRoot:     gcTimestamp(),
		labelKeyWendyLayer: "true",
	}

	err = content.WriteBlob(ctx, cs, dgst, reader, ocispec.Descriptor{
		Digest: expected,
		Size:   size,
	}, content.WithLabels(labels))
	if err != nil {
		// If the blob already exists, that is fine.
		if errdefs.IsAlreadyExists(err) {
			c.logger.Debug("Layer already exists in content store",
				zap.String("digest", dgst),
			)
			return nil
		}
		return fmt.Errorf("writing layer %s: %w", dgst, err)
	}

	c.logger.Info("Wrote layer to content store",
		zap.String("digest", dgst),
		zap.Int64("size", size),
	)
	return nil
}

func layerMediaType(compression agentpb.RunContainerLayerHeader_CompressionType, gzip bool) string {
	switch compression {
	case agentpb.RunContainerLayerHeader_COMPRESSION_ZSTD:
		return ocispec.MediaTypeImageLayerZstd
	case agentpb.RunContainerLayerHeader_COMPRESSION_NONE:
		return ocispec.MediaTypeImageLayer
	default: // COMPRESSION_GZIP (0) or unrecognised
		if gzip {
			return ocispec.MediaTypeImageLayerGzip
		}
		return ocispec.MediaTypeImageLayer
	}
}

// maxImageConfigBytes bounds the OCI image config blob accepted over the wire.
// A real config (Cmd/Entrypoint/Env/WorkingDir/User + metadata) is a few KiB;
// 1 MiB is generous headroom while still rejecting an abusive payload.
const maxImageConfigBytes = 1 << 20

// assembleLeaseExpiration bounds how long the assemble lease keeps the config
// and manifest blobs alive before the image record roots them. Only a backstop
// for an agent that dies mid-assemble; the happy path releases immediately.
const assembleLeaseExpiration = 30 * time.Minute

// assembledImageConfig is the image config AssembleImage writes: ocispec.Image
// with a config that also keeps the fields Docker adds to one (Healthcheck,
// OnBuild, Shell), so a deployed image still has the healthcheck its build
// declared (WDY-4447).
//
// The fields repeat ocispec.Image's, in its order. dockerspec.DockerOCIImage
// has the same fields but marshals "config" last, which would change the
// digest of every assembled image, not only of one that has a Docker field.
type assembledImageConfig struct {
	Created *time.Time `json:"created,omitempty"`
	Author  string     `json:"author,omitempty"`
	ocispec.Platform
	Config  dockerspec.DockerOCIImageConfig `json:"config,omitempty"`
	RootFS  ocispec.RootFS                  `json:"rootfs"`
	History []ocispec.History               `json:"history,omitempty"`
}

func (c *Client) AssembleImage(ctx context.Context, imageName string, layers []*agentpb.RunContainerLayerHeader, imageConfig []byte) error {
	// The release prefix belongs to verified registry releases
	// (ImportRelease): a direct run may not write an image under it.
	if strings.HasPrefix(normalizeImageName(imageName), services.ReleaseImagePrefix) || strings.HasPrefix(imageName, services.ReleaseImagePrefix) {
		return fmt.Errorf("image name %q is reserved for registry releases", imageName)
	}
	ctx = c.withNamespace(ctx)
	if err := ImageReplaceError(ctx, c.client, imageName); err != nil {
		return err
	}
	cleanupCtx := c.withNamespace(context.Background())
	cs := c.client.ContentStore()
	is := c.client.ImageService()

	// Config and manifest are unreferenced between their writes and is.Create,
	// and containerd's GC scheduler collects on any lease release. Hold a lease
	// across the whole assemble so nothing can be reaped inside that window.
	ctx, doneLease, err := c.client.WithLease(ctx, leases.WithExpiration(assembleLeaseExpiration))
	if err != nil {
		return fmt.Errorf("creating assemble lease: %w", err)
	}
	defer func() {
		if err := doneLease(cleanupCtx); err != nil {
			c.logger.Warn("Failed to release assemble lease; relying on expiration backstop",
				zap.Duration("expiration", assembleLeaseExpiration),
				zap.Error(err),
			)
		}
	}()

	// Store the image under the SAME normalized name that
	// CreateContainerWithProgress uses for its GetImage lookup. Without this,
	// a short ref like "app:latest" is stored verbatim here but looked up as
	// "docker.io/library/app:latest" at create time, missing the local store
	// and falling through to a (failing) registry pull.
	imageName = normalizeImageName(imageName)

	// Build OCI layer descriptors and diff IDs.
	var layerDescs []ocispec.Descriptor
	var diffIDs []digest.Digest
	for _, l := range layers {
		mediaType := layerMediaType(l.GetCompression(), l.GetGzip())

		dgst, err := digest.Parse(l.GetDigest())
		if err != nil {
			return fmt.Errorf("parsing layer digest %q: %w", l.GetDigest(), err)
		}

		layerDescs = append(layerDescs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    dgst,
			Size:      l.GetSize(),
		})

		diffID := l.GetDiffId()
		if diffID == "" {
			diffID = l.GetDigest()
		}
		did, err := digest.Parse(diffID)
		if err != nil {
			return fmt.Errorf("parsing diff ID %q: %w", diffID, err)
		}
		diffIDs = append(diffIDs, did)
	}

	// Build the OCI image config. When the caller supplies the original config
	// blob (chunk-diff path), preserve it so the runtime config — Cmd,
	// Entrypoint, Env, WorkingDir, User — survives reassembly; otherwise a
	// container created from this image would have no command and exit
	// immediately. We override RootFS.DiffIDs with the diff IDs we just computed
	// so the config always matches the layers in this manifest. When no config
	// is supplied we fall back to a minimal synthesized config (legacy callers).
	imgConfig := assembledImageConfig{
		Platform: ocispec.Platform{
			Architecture: "arm64",
			OS:           "linux",
		},
	}
	if len(imageConfig) > 0 {
		// A real OCI image config is small (a few KiB). Reject an oversized blob
		// before parsing so a misbehaving client cannot force a large allocation.
		if len(imageConfig) > maxImageConfigBytes {
			return fmt.Errorf("image config too large: %d > %d bytes", len(imageConfig), maxImageConfigBytes)
		}
		// Decode into the typed OCI struct: unknown/extra JSON fields are dropped
		// on the re-marshal below, so only well-formed config survives.
		if err := json.Unmarshal(imageConfig, &imgConfig); err != nil {
			return fmt.Errorf("parsing supplied image config: %w", err)
		}
	}
	// Always re-derive the security-critical layer binding from the diff IDs we
	// computed locally — never trust RootFS supplied over the wire.
	imgConfig.RootFS = ocispec.RootFS{
		Type:    "layers",
		DiffIDs: diffIDs,
	}
	configData, err := json.Marshal(imgConfig)
	if err != nil {
		return fmt.Errorf("marshaling image config: %w", err)
	}
	configDigest := digest.FromBytes(configData)

	// Write config to content store.
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    configDigest,
		Size:      int64(len(configData)),
	}
	if err := content.WriteBlob(ctx, cs, configDigest.String(), bytes.NewReader(configData), configDesc); err != nil {
		if !errdefs.IsAlreadyExists(err) {
			return fmt.Errorf("writing config blob: %w", err)
		}
	}

	// Build OCI manifest.
	manifest := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    layerDescs,
	}
	manifest.SchemaVersion = 2
	manifestData, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("marshaling manifest: %w", err)
	}
	manifestDigest := digest.FromBytes(manifestData)

	// Write manifest to content store. The gc.ref.content.* labels are what make
	// the config and layers reachable from the manifest — without them the image
	// record roots only the manifest itself and the config blob is collected on
	// the next GC sweep, leaving a container with no Cmd/Env/WorkingDir.
	manifestDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    manifestDigest,
		Size:      int64(len(manifestData)),
	}
	manifestLabels := map[string]string{
		"containerd.io/gc.ref.content.config": configDigest.String(),
	}
	for i, l := range layerDescs {
		manifestLabels["containerd.io/gc.ref.content.l."+strconv.Itoa(i)] = l.Digest.String()
	}
	if err := content.WriteBlob(ctx, cs, manifestDigest.String(), bytes.NewReader(manifestData), manifestDesc,
		content.WithLabels(manifestLabels)); err != nil {
		if !errdefs.IsAlreadyExists(err) {
			return fmt.Errorf("writing manifest blob: %w", err)
		}
		// An identical manifest written by an older agent carries no gc.ref
		// labels, so its config stays unreachable. Apply them to the existing
		// blob rather than leaving the device permanently poisoned.
		fieldpaths := make([]string, 0, len(manifestLabels))
		for k := range manifestLabels {
			fieldpaths = append(fieldpaths, "labels."+k)
		}
		if _, uerr := cs.Update(ctx, content.Info{
			Digest: manifestDigest,
			Labels: manifestLabels,
		}, fieldpaths...); uerr != nil {
			return fmt.Errorf("labelling existing manifest blob: %w", uerr)
		}
	}

	// Both delivery transports and operator writes serialize their final
	// reference mutation through the same store. Content assembly stays outside
	// this boundary so PrepareImage can wait for concurrent WriteChunks calls.
	err = delivery.Commit(ctx, c.deliverySource, imageName, manifestDigest.String(), func() (string, error) {
		image, err := is.Get(ctx, imageName)
		if errdefs.IsNotFound(err) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		return image.Target.Digest.String(), nil
	}, func() error {
		_, err := is.Create(ctx, images.Image{
			Name:   imageName,
			Target: manifestDesc,
		})
		if err != nil {
			if errdefs.IsAlreadyExists(err) {
				_, err = is.Update(ctx, images.Image{
					Name:   imageName,
					Target: manifestDesc,
				})
				if err != nil {
					return fmt.Errorf("updating image %q: %w", imageName, err)
				}
			} else {
				return fmt.Errorf("creating image %q: %w", imageName, err)
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	c.logger.Info("Assembled image",
		zap.String("name", imageName),
		zap.Int("layers", len(layers)),
		zap.String("manifest_digest", manifestDigest.String()),
	)
	return nil
}

// wrapWithDebugpy modifies the command args to run through debugpy for remote debugging.
// It injects "-m debugpy --listen 127.0.0.1:5678" after the Python binary.
//
// SECURITY (WDY-1010): the listener binds loopback only, never 0.0.0.0. debugpy
// exposes an unauthenticated DAP endpoint with full Python RCE; binding all
// interfaces made that reachable by anyone on the device's network during a
// debug session. Remote attach reaches the listener through a device-side
// tunnel (e.g. SSH/`wendy` port-forward) terminating on the device's loopback.
func wrapWithDebugpy(args []string) []string {
	debugpyArgs := []string{"-m", "debugpy", "--listen", "127.0.0.1:5678"}

	if len(args) > 0 {
		base := args[0]
		if i := strings.LastIndex(base, "/"); i >= 0 {
			base = base[i+1:]
		}
		if base == "python" || base == "python3" || strings.HasPrefix(base, "python3.") {
			// python3 app.py -> python3 -m debugpy --listen 127.0.0.1:5678 app.py
			result := make([]string, 0, len(args)+len(debugpyArgs))
			result = append(result, args[0])
			result = append(result, debugpyArgs...)
			result = append(result, args[1:]...)
			return result
		}
	}

	// No python binary found; prepend python3 -m debugpy.
	result := make([]string, 0, len(args)+len(debugpyArgs)+1)
	result = append(result, "python3")
	result = append(result, debugpyArgs...)
	result = append(result, args...)
	return result
}

// CreateContainer creates (or replaces) a container in containerd for the given
// app. It builds an OCI runtime specification from the app config and request
// parameters, unpacks the image, and registers the container.
func (c *Client) CreateContainer(ctx context.Context, req *agentpb.CreateContainerRequest, appCfg *appconfig.AppConfig) error {
	return c.CreateContainerWithProgress(ctx, req, appCfg, nil)
}

func toCreateContainerProgress(progress UnpackProgress) *agentpb.CreateContainerProgress {
	switch progress.Phase {
	case "start":
		return &agentpb.CreateContainerProgress{
			Phase:       agentpb.CreateContainerProgress_UNPACKING,
			TotalLayers: int32(progress.TotalLayers),
		}
	case "layer-start":
		return &agentpb.CreateContainerProgress{
			Phase:       agentpb.CreateContainerProgress_UNPACKING,
			LayerIndex:  int32(progress.LayerIndex),
			TotalLayers: int32(progress.TotalLayers),
			LayerSize:   progress.LayerSize,
		}
	case "layer":
		return &agentpb.CreateContainerProgress{
			Phase:          agentpb.CreateContainerProgress_APPLYING_LAYER,
			LayerIndex:     int32(progress.LayerIndex),
			TotalLayers:    int32(progress.TotalLayers),
			LayerSize:      progress.LayerSize,
			ReusedSnapshot: progress.Reused,
		}
	default:
		return nil
	}
}

func (c *Client) CreateContainerWithProgress(ctx context.Context, req *agentpb.CreateContainerRequest, appCfg *appconfig.AppConfig, onProgress services.ProgressFunc) error {
	return c.createContainer(ctx, req, appCfg, onProgress, false)
}

// ValidateContainer makes every check CreateContainerWithProgress makes
// before it replaces an existing container of the same name, and stops there:
// it creates and replaces nothing. A multi-service deploy validates each
// service before replacing any, so a service that would fail leaves the whole
// app on its previous version (WDY-3850). It may pull and unpack the image,
// which the create that follows then reuses.
func (c *Client) ValidateContainer(ctx context.Context, req *agentpb.CreateContainerRequest, appCfg *appconfig.AppConfig) error {
	return c.createContainer(ctx, req, appCfg, nil, true)
}

// createContainer is CreateContainerWithProgress, or with validateOnly only
// its prepare phase (see ValidateContainer).
func (c *Client) createContainer(ctx context.Context, req *agentpb.CreateContainerRequest, appCfg *appconfig.AppConfig, onProgress services.ProgressFunc, validateOnly bool) (retErr error) {
	createStarted := time.Now()
	var replaceDuration, imageResolveDuration, unpackDuration, specDuration, snapshotDuration time.Duration
	var replacedExisting bool

	ctx = c.withNamespace(ctx)

	// Derive the app identity. appCfg.AppID is the authoritative source; fall
	// back to req.GetAppName() for raw RPC calls that arrive without a parsed
	// AppConfig. We use a local variable (not a struct mutation) so the caller's
	// AppConfig is unchanged and concurrent/retry uses see a stable value.
	//
	// Validate before assigning to the named variables so that no unvalidated
	// RPC-controlled value ever reaches downstream helpers, even if future
	// refactors reorder code below this block (SOC2-CC6, ISO27001-A.8, NIST-SI-10).
	if err := appconfig.ValidateVirtualNetwork(appCfg.Entitlements); err != nil {
		return err
	}
	rawAppID := appCfg.AppID
	if rawAppID == "" {
		rawAppID = req.GetAppName()
	}
	rawServiceName := appCfg.ServiceName

	if err := appconfig.ValidateAppID(rawAppID); err != nil {
		c.logger.Warn("CreateContainer rejected: invalid app ID",
			zap.String(logfields.AppID, sanitizeForLog(rawAppID, 253)), zap.Error(err))
		return fmt.Errorf("invalid app ID: %w", err)
	}
	if rawServiceName != "" {
		if err := appconfig.ValidateServiceName(rawServiceName); err != nil {
			c.logger.Warn("CreateContainer rejected: invalid service name",
				zap.String(logfields.AppID, sanitizeForLog(rawAppID, 253)),
				zap.String("service_name", sanitizeForLog(rawServiceName, 57)),
				zap.Error(err))
			return fmt.Errorf("invalid service name: %w", err)
		}
	}
	// Cloud stores the release id as a UUID; a label it would refuse to read
	// back must not be written.
	if req.ReleaseId != nil && !isCanonicalUUID(req.GetReleaseId()) {
		return fmt.Errorf("invalid release id: want a canonical lowercase UUID")
	}

	// Both values are now validated; promote to short names for readability.
	appID, serviceName := rawAppID, rawServiceName
	if _, err := appconfig.RecordingAudioGrant(appID, serviceName, appCfg.Entitlements); err != nil {
		return err
	}
	containerName := ContainerName(appID, serviceName)
	unlockNetwork := c.lockNetworkOperation(containerName)
	defer unlockNetwork()
	unlockNAN := c.lockNANOperation(appID)
	defer unlockNAN()
	lockStarted := time.Now()
	c.mu.Lock()
	lockWait := time.Since(lockStarted)
	nanLease := nanCreateLease{client: c, ctx: ctx, appID: appID, validating: validateOnly}
	defer func() {
		c.mu.Unlock()
		nanLease.finish(&retErr)
	}()

	// Reject creation while a concurrent StopContainer is tearing down this app.
	// Without this check a new container could be created after resolveStopOrder
	// snapshots the container list, leaving it running after StopContainer returns
	// (TOCTOU; SOC2-CC6, NIST-AC-3, ISO27001-A.8).
	if c.appStopping[appID] {
		return fmt.Errorf("app %q is currently being stopped; retry after stop completes", appID)
	}

	desiredNetworkIdentity := ""
	if networkSandboxEligible(serviceName, appCfg.Entitlements) {
		desiredNetworkIdentity = networkIdentity(appCfg.Isolation, appCfg.Entitlements)
	}
	var reusedNetworkSandbox *networkSandbox
	reusedNetworkSandboxCommitted := false
	defer func() {
		// Validation/spec/snapshot/container failures after the old task was
		// removed must not leave a CNI namespace detached from any container.
		if reusedNetworkSandbox != nil && !reusedNetworkSandboxCommitted {
			c.destroyNetworkSandbox(context.WithoutCancel(ctx), containerName)
		}
	}()

	// Canonicalise the image reference so older CLIs sending Docker short
	// names like "python:3.11-slim" still resolve correctly under containerd's
	// strict parser, which would otherwise read "3.11-slim" as a port.
	imageName := normalizeImageName(req.GetImageName())

	report := func(p *agentpb.CreateContainerProgress) {
		if onProgress != nil {
			onProgress(p)
		}
	}

	logFields := []zap.Field{
		zap.String("container_name", containerName),
		zap.String(logfields.AppID, appID),
		zap.String("image", imageName),
	}
	if serviceName != "" {
		logFields = append(logFields, zap.String("service_name", serviceName))
	}
	if validateOnly {
		c.logger.Info("Validating container", logFields...)
	} else {
		c.logger.Info("Creating container", logFields...)
	}

	// Determine version from the app config or default.
	version := appCfg.Version
	if version == "" {
		version = "latest"
	}

	// A replace builds and checks everything it can while the old container
	// still runs, so a redeploy refused for its image, config or entitlements
	// leaves the previous version running (WDY-3850). Only the steps that need
	// the old container gone follow its removal, in the swap further down.
	existing, err := c.client.LoadContainer(ctx, containerName)
	if err != nil {
		existing = nil
	}
	replacedExisting = existing != nil
	if existing != nil {
		// Pause the restart monitor for this name for the rest of this
		// function: without it, a crash-looping app's next tick can call
		// StartContainer on this same container between our kill and delete
		// below, resurrecting the task and racing us (observed live:
		// "cannot delete running task: failed precondition"). Held through
		// the new container's creation further down too, so the monitor
		// cannot also race the fresh task being started. It starts here,
		// before the swap: a restart the monitor began while this create
		// pulls and prepares would wait on the container's lock and then
		// start the new container. A refused redeploy resumes restarts of the
		// old container when it returns. A validation creates no container,
		// so a restart waiting on it restarts the old one, as it should.
		if !validateOnly {
			resumeRestarts := c.suppressRestarts(containerName)
			defer resumeRestarts()
		}
	}

	// SECURITY (WDY-1093): refuse to start a bluetooth container when the D-Bus
	// proxy is unavailable, rather than silently starting it without the filter.
	if err := c.requireDBusProxy(appCfg, containerName); err != nil {
		return err
	}
	if err := requireAvahi(appCfg, containerName); err != nil {
		return err
	}
	if hasAvahi(appCfg) && c.avahiManager == nil {
		return fmt.Errorf("avahi bridge manager is not configured")
	}
	if appCfg.HasEntitlement(appconfig.EntitlementNotifications) && c.systemAPISocketProvider == nil {
		return fmt.Errorf("notifications entitlement unavailable: app System API socket manager is not configured")
	}
	if appCfg.HasEntitlement(appconfig.EntitlementEpisodeWrite) && c.dataSocketProvider == nil {
		return fmt.Errorf("episode-write entitlement unavailable: app data socket manager is not configured")
	}

	worldPublish, worldSubscribe, worldEnabled, err := appconfig.WorldAccess(appCfg.Entitlements)
	if err != nil {
		return err
	}
	var worldDeployment uint64
	if worldEnabled {
		if c.worldSocketProvider == nil {
			return fmt.Errorf("world publication provider unavailable")
		}
		worldDeployment, err = worldGeneration()
		if err != nil {
			return fmt.Errorf("allocating world deployment identity: %w", err)
		}
		if _, err = appconfig.WorldCgroupSuffix(appID, serviceName, worldDeployment); err != nil {
			return err
		}
	}

	// Try the local image store first. The device-local registry shares
	// containerd's content store, so anything just pushed to it is already
	// available via GetImage — pulling would just round-trip bytes over
	// loopback. Fall back to a pull only on miss; use PlainHTTP for the
	// local-registry case.
	var image containerd.Image
	phaseStarted := time.Now()
	report(&agentpb.CreateContainerProgress{Phase: agentpb.CreateContainerProgress_UNPACKING})
	if strings.HasPrefix(imageName, services.ReleaseImagePrefix) {
		// A registry release is created only from the image its signed
		// manifest digest names: the digest is checked on the very image
		// object the container is made from, so no lookup sits between the
		// check and the create. It is only ever written by ImportRelease and
		// never pulled by name.
		name, signed, refErr := splitReleaseRef(imageName)
		if refErr != nil {
			return refErr
		}
		if image, err = c.releaseImage(ctx, name, signed); err != nil {
			return err
		}
	} else {
		image, err = c.client.GetImage(ctx, imageName)
	}
	if err != nil {
		c.logger.Info("Image not in local store, attempting pull from registry",
			zap.String("image", imageName),
		)
		pullOpts := []containerd.RemoteOpt{containerd.WithPullUnpack}
		if isLocalRegistryImage(imageName) {
			pullOpts = append(pullOpts,
				containerd.WithResolver(docker.NewResolver(docker.ResolverOptions{PlainHTTP: true})),
			)
		}
		image, err = c.client.Pull(ctx, imageName, pullOpts...)
		if err != nil {
			return fmt.Errorf("getting/pulling image %q: %w", imageName, err)
		}
	}
	imageResolveDuration = time.Since(phaseStarted)

	// Unpack the image into the snapshotter if not already done.
	reportUnpack := func(progress UnpackProgress) {
		if mapped := toCreateContainerProgress(progress); mapped != nil {
			report(mapped)
		}
	}
	phaseStarted = time.Now()
	unpacked, err := c.imageUnpacked(ctx, image)
	if err != nil {
		c.logger.Warn("Failed to check if image is unpacked", zap.Error(err))
	}
	unpackAfterSwap := false
	if !unpacked {
		c.logger.Info("Unpacking image", zap.String("image", imageName))
		if err := c.UnpackImage(ctx, image, reportUnpack); err != nil {
			// WDY-3799: layer snapshots that are not stacked on their parents
			// cannot be replaced while a container still runs on them. When
			// that is only the container this create replaces, retry once it
			// is gone. Any other user would still block the retry, so refuse
			// while the old container still runs.
			var blocked *layerRepairBlockedError
			if existing == nil || !errors.As(err, &blocked) || !blocked.onlyBlockedBy(containerName) {
				return fmt.Errorf("unpacking image %q: %w", imageName, err)
			}
			c.logger.Info("Image repair is blocked; retrying after the existing container is removed",
				zap.String("image", imageName), zap.Error(err))
			unpackAfterSwap = true
		}
	}
	unpackDuration = time.Since(phaseStarted)

	// Read the image's OCI config (CMD, ENTRYPOINT, ENV, WorkingDir). An image
	// whose config cannot be read is unusable: falling back to defaults would
	// discard Cmd/Entrypoint/Env/WorkingDir and silently run /bin/sh in place of
	// the application, which exits 0 immediately and presents as a crash loop
	// with no explanation (WDY-2009).
	phaseStarted = time.Now()
	imageSpec, err := image.Spec(ctx)
	if err != nil {
		return fmt.Errorf("reading image config for %q (image is incomplete or corrupt): %w", imageName, err)
	}

	// Build the container command: explicit request Cmd > image config >
	// /bin/sh, with UserArgs appended to whichever base won.
	args := containerArgs(req.GetCmd(), req.GetUserArgs(), imageSpec.Config)

	// Wrap Python commands with debugpy for remote debugging (only in debug mode).
	if appCfg.Debug && appCfg.Language == "python" {
		args = wrapWithDebugpy(args)
	}

	// Build the working directory: explicit request > image config > /.
	workingDir := req.GetWorkingDir()
	if workingDir == "" && imageSpec.Config.WorkingDir != "" {
		workingDir = imageSpec.Config.WorkingDir
	}
	if workingDir == "" {
		workingDir = "/"
	}

	// Build environment variables.
	// Order: image built-in env → user-provided env (from request) → PATH/TERM
	// defaults (only when absent) → Wendy system env → OTEL injection.
	// WENDY_* vars appear last so they always win in OCI semantics (last KEY
	// wins); PATH and TERM are generic fallbacks that must not clobber values
	// the image or the caller already set (WDY-1825).
	wendyEnv, err := buildContainerBaseEnv(appID, serviceName)
	if err != nil {
		return fmt.Errorf("building container env: %w", err)
	}
	if err := validateUserEnv(req.GetEnv()); err != nil {
		return fmt.Errorf("invalid env var in request (SOC2-CC6, NIST-SI-10): %w", err)
	}
	// A deployed release's configuration may not set what the agent sets in
	// the container itself (appconfig.AgentEnvPrefixes, AgentEnvNames); the
	// postbox refuses the statement first, this keeps the rule at the source.
	if strings.HasPrefix(imageName, services.ReleaseImagePrefix) {
		for _, kv := range req.GetEnv() {
			if key, _, _ := strings.Cut(kv, "="); appconfig.IsAgentEnvName(key) {
				return fmt.Errorf("env key %q is set by the agent and cannot be configured", key)
			}
		}
	}
	env := mergeContainerEnv(imageSpec.Config.Env, req.GetEnv(), wendyEnv)
	ros2Env, err := buildROS2Env(appCfg, appID, serviceName)
	if err != nil {
		// Fail the create rather than start a ROS 2 container with no
		// ROS_DOMAIN_ID, which silently lands it on the global default domain 0.
		return fmt.Errorf("resolving ROS 2 environment for %q: %w", appID, err)
	}
	for _, entry := range ros2Env {
		if entry == "CYCLONEDDS_URI="+cycloneDDSBeyondDeviceConfig(nil, false) {
			c.logger.Info("ROS discovery uses loopback only at container creation; recreate the app after network interfaces change",
				zap.String(logfields.AppID, appID))
		}
	}
	env = append(env, ros2Env...)
	env = injectOTELEnvIfNeeded(env, appCfg, appID)

	// Build OCI spec using local oci package, then apply entitlements.
	spec := localoci.DefaultSpec("rootfs", args)
	spec.Process.Cwd = workingDir
	spec.Process.Env = env
	if spec.Linux == nil {
		spec.Linux = &localoci.Linux{}
	}

	// Apply the NVIDIA CDI spec before entitlements so that entitlements can
	// override CDI-injected env vars (e.g. NVIDIA_VISIBLE_DEVICES=void → =all).
	if needsNvidiaCDI(appCfg) {
		if cdiErr := c.applyNvidiaCDI(spec); cdiErr != nil {
			// A CDI spec that names devices this host cannot resolve is a
			// broken hand-off, not an absent one: give a gpu-entitled app that
			// container and it starts cleanly, then dies at its first CUDA
			// call with a message naming neither the container nor the device
			// — which is how a provisioning failure comes to look like an app
			// bug. Fail the create so the error reaches the deploy that caused
			// it.
			//
			// Deliberately narrow. applyNvidiaCDI returns this error only when
			// NVIDIA CDI provisioning is present and unusable; a host with no
			// CDI spec at all still warns and continues, because the gpu
			// entitlement discovers and injects the NVIDIA nodes by itself
			// (see oci.applyGPU) and plenty of boards — a Pi with DRM, an AMD
			// box, any host without nvidia-ctk — legitimately have no spec to
			// apply. A display-only app stays best-effort for the same reason.
			if appCfg.HasEntitlement(appconfig.EntitlementGPU) && errors.Is(cdiErr, cdi.ErrDevicesUnresolved) {
				return fmt.Errorf("provisioning NVIDIA devices for gpu entitlement: %w", cdiErr)
			}
			c.logger.Warn("NVIDIA CDI provisioning incomplete; continuing",
				zap.String("app_id", appID), zap.Error(cdiErr))
		}
	}
	if needsQualcommNPURuntime(appCfg) {
		c.applyQualcommNPURuntime(spec, true)
	}

	var hostResolvConfPath string
	if entitlementsUseHostNetwork(appCfg.Entitlements) {
		if systemdResolvedStubAvailable() {
			path, writeErr := writeHostResolvConf()
			if writeErr != nil {
				c.logger.Warn("host DNS: could not prepare systemd-resolved stub configuration; falling back to a host resolver file that will not follow later replacements",
					zap.String(logfields.AppID, appID), zap.Error(writeErr))
			} else {
				hostResolvConfPath = path
			}
		} else {
			c.logger.Warn("host DNS: systemd-resolved stub is unavailable; falling back to a host resolver file that will not follow later replacements",
				zap.String(logfields.AppID, appID), zap.String("stub", systemdResolvedStubAddress))
		}
	}

	// The host socket directories are left out: the sockets are prepared in
	// the swap, after the old container has released its own, and
	// ApplyHostSockets mounts them there.
	opts := localoci.ApplyOptions{
		HostResolvConfPath: hostResolvConfPath,
	}
	// Pass a shallow copy of appCfg with AppID and ServiceName set to the
	// derived (validated) values. This ensures ApplyEntitlements always receives
	// a non-empty AppID even when the caller used the raw-RPC fallback path
	// where appCfg.AppID was empty and appID was derived from req.GetAppName().
	entCfg := *appCfg
	entCfg.AppID = appID
	entCfg.ServiceName = serviceName
	// Plan the new container's bounded mount before stopping the old stack,
	// even when that stack recovered a pre-hash persisted mount. Prepare must
	// create this directory after the swap, before NewContainer consumes it.
	if hasAvahi(&entCfg) {
		opts.AvahiProxySocketDir = c.avahiManager.ProxySocketDir(containerName)
	}
	if entCfg.HasEntitlement(appconfig.EntitlementNAN) {
		nanLease.attempted = true
		c.mu.Unlock()
		ndi, nanErr := prepareNANEntitlement(ctx, appID)
		c.mu.Lock()
		if nanErr != nil {
			return fmt.Errorf("preparing nan entitlement: %w", nanErr)
		}
		opts.NANDataInterface = ndi
		opts.NANClientDirectory = nanAppClientDir(appID)
	}

	// Pre-create v4l2loopback camera nodes before ApplyEntitlements runs, for
	// apps with the camera entitlement or its deprecated alias, video
	// (shouldEnsureCameraNodes). This works even though the node is created
	// before applyCamera's mounts/cgroup rules are added to spec below:
	// applyCamera (entitlements.go:773-851, cited at client.go:195-197) both
	// bind-mounts the host's live /dev tree into the container AND allows the
	// whole V4L2 major (81) with the minor left unrestricted, so any node
	// that exists on the host by the time the container starts is visible
	// in-container with no further spec change required. Best-effort and
	// nil-provider-safe (SyncCameraLoopbacks/EnsureCameraNodes swallow their
	// own errors) — module absence is the production default until Branch F
	// ships the v4l2loopback kernel module, and a camera-node failure must
	// never block creation of an otherwise-valid container.
	if c.cameraLoopbackProvider != nil && shouldEnsureCameraNodes(&entCfg) {
		if err := c.cameraLoopbackProvider.EnsureCameraNodes(ctx); err != nil {
			c.logger.Warn("ensuring camera loopback nodes failed", zap.String(logfields.AppID, appID), zap.Error(err))
		}
	}

	if err := entitlementRoleError(ctx, &entCfg); err != nil {
		return err
	}
	if err := localoci.ApplyEntitlements(spec, &entCfg, opts); err != nil {
		return fmt.Errorf("applying entitlements: %w", err)
	}

	// DEPRECATION (specs/2026-07-05-network-bridge-default-design.md): warn,
	// but do not change behavior, when a network entitlement omits "mode" — it
	// currently maps to host networking (every port the app binds becomes
	// reachable on the device's real interfaces), which is being deprecated in
	// favor of an eventual isolated "bridge" default. This never affects
	// container creation; it only informs.
	if hasImplicitHostNetworkMode(entCfg.Entitlements) {
		c.logger.Warn(
			`network entitlement without an explicit "mode" currently uses host networking (ports are publicly reachable). This default will change to isolated networking in a future release. Set "mode": "host" to keep host networking, or use "mode": "virtual" with "internet": true for isolated networking with outbound internet.`,
			zap.String(logfields.AppID, appID))
	}

	// Set the cgroup path here — client.go is the sole authority so there is
	// no risk of divergence with entitlements.go. SetDeviceCapabilities only
	// adds the cgroup namespace and mount; it no longer sets CgroupsPath.
	// "@" is used as separator because it cannot appear in a valid appID
	// ([a-zA-Z0-9._-]) or serviceName ([a-z][a-z0-9-]*), eliminating the
	// collision risk that a hyphen separator would have introduced.
	//   - Single-container: "system.slice:{systemdSvc}:{appID}"
	//   - Multi-service:    "system.slice:{systemdSvc}:{appID}@{serviceName}"
	// On cgroup v2 both sit under /wendy-apps, the shared app memory budget.
	//
	// INVARIANT: ApplyEntitlements and CDI helpers must not set CgroupsPath.
	// The assertion below detects any future violation at runtime (SOC2-CC6).
	if spec.Linux.CgroupsPath != "" {
		return fmt.Errorf("security: CgroupsPath was unexpectedly set before assignment (%q); ApplyEntitlements or CDI must not set it", spec.Linux.CgroupsPath)
	}
	spec.Linux.CgroupsPath = appcgroup.ContainerPath(appID, serviceName, appcgroup.Unified())
	if worldEnabled {
		suffix, err := appconfig.WorldCgroupSuffix(appID, serviceName, worldDeployment)
		if err != nil {
			return err
		}
		// Preserve the shared cgroup v2 memory budget while identifying the
		// exact World service deployment to its Unix socket.
		spec.Linux.CgroupsPath = appcgroup.ContainerPath(suffix, "", appcgroup.Unified())
	}

	// Apply CPU/memory/PID ceilings from wendy.json (per-service overrides
	// the app-level default). Malformed values are rejected here rather than
	// silently running the container unbounded. CLI-side validation should
	// catch these first, but the agent must not trust the request blindly.
	if err := localoci.ApplyResourceLimits(spec, appCfg.ResolveResourcesForService(serviceName)); err != nil {
		return fmt.Errorf("applying resource limits: %w", err)
	}

	report(&agentpb.CreateContainerProgress{Phase: agentpb.CreateContainerProgress_CREATING_CONTAINER})

	// Persist isolation + this service's dependsOn so appIsolation/appServices
	// can be rebuilt after an agent restart (RebuildAppStateCaches). Single-
	// service apps have no Services entry, so dependsOn stays nil.
	var dependsOn []string
	if serviceName != "" && appCfg.Services != nil {
		if sc := appCfg.Services[serviceName]; sc != nil {
			dependsOn = sc.DependsOn
		}
	}
	labels := wendyLabels(appID, serviceName, version, req.GetRestartPolicy(), appCfg.Entitlements, appCfg.Isolation, dependsOn)
	if worldEnabled {
		labels[worldGenerationLabel] = strconv.FormatUint(worldDeployment, 10)
	}
	addReleaseIdentity(labels, image.Target().Digest.String(), req.ReleaseId)
	if identities := captureSerialIdentities(appCfg.Entitlements); len(identities) > 0 {
		encoded, err := json.Marshal(identities)
		if err != nil {
			return fmt.Errorf("encoding serial device identities: %w", err)
		}
		labels[labelKeySerialIdentities] = string(encoded)
	}
	if desiredNetworkIdentity != "" {
		labels[labelKeyNetworkIdentity] = desiredNetworkIdentity
	}
	// How a camera app gets its camera, set only at create: the label is what
	// tells a sharing container from one made before sharing existed (R4).
	addCameraShareLabel(labels, entCfg.Entitlements)

	// Publish the resolved ROS 2 configuration as a container label so the
	// agent can discover ROS 2 containers at runtime and configure the CLI
	// sidecar with the right distro and DDS domain (WDY-884, WDY-1332).
	if ros2 := appCfg.ResolveROS2ConfigForService(serviceName); ros2 != nil {
		if v := appconfig.ROS2AnnotationValue(ros2, appID); v != "" {
			labels[appconfig.ROS2AnnotationKey] = v
		}
	}

	// Inject /etc/hosts bind-mount for services of isolated apps so service
	// names resolve via CNI-assigned IPs. c.mu is held here (defer Unlock
	// above), as mountServiceHosts requires.
	if err := c.mountServiceHosts(ctx, spec, appCfg, appID, serviceName); err != nil {
		return err
	}

	// Give each private network the resolver at its own bridge gateway.
	if needsGatewayDNS(appCfg.Isolation, appCfg.Entitlements) {
		if resolvPath, err := writeMeshResolvConf(appID); err == nil {
			localoci.InjectResolvMount(spec, resolvPath)
		} else {
			if _, virtual := appconfig.VirtualNetwork(appCfg.Entitlements); virtual {
				return fmt.Errorf("creating virtual network resolv.conf for %q: %w", appID, err)
			}
			c.logger.Warn("bridge/wendy net: resolv.conf setup failed; container keeps image resolv.conf",
				zap.String("app_id", appID), zap.Error(err))
		}
	}

	// Every service of a shared-ipc group, primary and secondary alike, mounts
	// the group's shm segment. Creating the host dir alone is not enough —
	// without the bind mount a service keeps its private tmpfs /dev/shm and
	// never shares segments with the others. The namespace join itself waits
	// for the swap below.
	if appCfg.Isolation == "shared-ipc" {
		shmPath, shmErr := ensureSharedSHM(appID)
		if shmErr != nil {
			return shmErr
		}
		localoci.RemoveDefaultSHM(spec)
		spec.Mounts = append(spec.Mounts, localoci.SharedSHMMount(shmPath))
	}

	// Remove duplicate device nodes before handing the spec to runc: independent
	// provisioners (CDI/L4T-CSV GPU setup and the gpu entitlement) can add the
	// same node, and runc mknod()s each entry, so a duplicate path would fail
	// container creation with EEXIST.
	localoci.DedupeDevices(spec)

	// Check the mounts assembled so far while the old container still runs.
	// The swap adds the host socket and namespace mounts, then checks again.
	if err := localoci.ValidateMounts(spec); err != nil {
		return err
	}
	streamOption, err := recordingStreamsOption(appCfg.Entitlements)
	if err != nil {
		return fmt.Errorf("preparing recording stream declarations: %w", err)
	}
	secretOption, err := secretCreateOptions(ctx, appID, spec, labels)
	if err != nil {
		return err
	}
	specDuration = time.Since(phaseStarted)
	// Before the old version is removed: a refused deploy leaves it running.
	if err := c.checkHostPorts(ctx, appID, entCfg.Entitlements); err != nil {
		return err
	}
	var primary containerd.Container
	var primaryPID uint32
	if appconfig.IsSharedNamespaceIsolation(appCfg.Isolation) {
		primary, primaryPID, err = c.sharedPrimary(ctx, appID, containerName)
		if err != nil {
			return fmt.Errorf("finding shared network owner: %w", err)
		}
		if primary != nil {
			primaryLabels, err := primary.Labels(ctx)
			if err != nil {
				return fmt.Errorf("reading shared network policy: %w", err)
			}
			if sharedNetworkConflict(ctx, validateOnly, primary.ID(), primaryLabels, appCfg.Entitlements) {
				return fmt.Errorf("service %q and primary %q share a network namespace and require the same virtual network policy", serviceName, primary.ID())
			}
			if _, virtual := appconfig.VirtualNetwork(appCfg.Entitlements); virtual {
				labels[labelSharedVirtualNetwork] = "true"
			}
		}
	}
	if validateOnly {
		return nil
	}

	// The swap: remove the old container, then create the new one. Each step
	// from here on needs the old container gone. containerd has no rename, so
	// the container ID must be free. The WDY-3799 repair may need the old
	// container's snapshots released. The socket managers record one owner
	// per service, so the old container must release its sockets before the
	// new one claims them. The D-Bus proxy is keyed by the container name, and
	// a redeployed shared-namespace primary would otherwise find its own old
	// task alive and join it.
	phaseStarted = time.Now()
	if existing != nil {
		oldSpec, _ := existing.Spec(ctx)
		oldNPUTaskRetained := false
		// From here on the old container loses its network and its task, so
		// a failure leaves the app without a running version, even when the
		// delete itself is what fails. Say so, or the user would assume the
		// previous version is still up.
		defer func() {
			if retErr != nil && !oldNPUTaskRetained {
				retErr = fmt.Errorf("%w; the previous version of %q was stopped and is no longer running", retErr, containerName)
			}
		}()

		var oldWorldGeneration uint64
		oldHadSystemAPI := false
		oldHadData := false
		retiredMesh := false
		oldHadNAN := false
		oldUsesFastRPC := false
		oldSharedCamera := false
		if oldLabels, labelErr := existing.Labels(ctx); labelErr == nil {
			oldSharedCamera = sharesCamera(oldLabels)
			oldEntitlements := networkWiringEntitlements(oldLabels)
			if entitlementsContain(oldEntitlements, appconfig.EntitlementWorld) {
				oldWorldGeneration, err = worldGenerationFromLabels(oldLabels)
				if err != nil {
					return err
				}
			}
			oldHadSystemAPI = entitlementsContain(oldEntitlements, appconfig.EntitlementNotifications)
			oldHadData = entitlementsContain(oldEntitlements, appconfig.EntitlementEpisodeWrite)
			oldHadNAN = hasNANEntitlement(oldEntitlements)
			oldSpec, _ := existing.Spec(ctx)
			oldUsesFastRPC = entitlementsContain(oldEntitlements, appconfig.EntitlementNPU) && specMayUseFastRPC(oldSpec)
			if oldLabels[labelKeyNetworkIdentity] == desiredNetworkIdentity {
				reusedNetworkSandbox, _ = c.reusableNetworkSandbox(ctx, containerName, desiredNetworkIdentity)
				if reusedNetworkSandbox == nil && oldSpec != nil {
					reusedNetworkSandbox, _ = c.recoverNetworkSandbox(ctx, existing, desiredNetworkIdentity, oldLabels, oldSpec)
				}
			}
			if reusedNetworkSandbox == nil {
				if _, meshApp := findMeshEntitlement(oldEntitlements); meshApp {
					if err := c.retireMeshNetwork(containerName, oldLabels, c.serviceIPs[appID][serviceName]); err != nil {
						return fmt.Errorf("retiring previous app network: %w", err)
					}
					c.forgetRetiredMeshIP(oldLabels)
					retiredMesh = true
				}
				c.purgePersistedNetworkSandbox(ctx, existing, oldLabels, oldSpec)
			}
			// The old task goes down below: its siblings stop resolving it.
			c.dropServiceAddressLocked(ctx, containerName, oldLabels)
		} else {
			return fmt.Errorf("reading previous container network ownership: %w", labelErr)
		}
		if reusedNetworkSandbox == nil {
			// Identity mismatch, unhealthy namespace, legacy container, or a
			// non-CNI configuration: release every external network side effect
			// before the old task disappears.
			c.destroyNetworkSandbox(ctx, containerName)
		} else {
			c.logger.Debug("Retaining compatible network sandbox across container replacement",
				zap.String("container_name", containerName), zap.String("netns", reusedNetworkSandbox.path))
		}
		c.logger.Info("Removing existing container", zap.String("container_name", containerName))
		// Terminate the old task's whole process group — not just init — and
		// wait for it to exit. NAN apps get grace for supplicant cleanup;
		// FastRPC NPU apps must finish owner-directed SDK cleanup without forced kill.
		// A surviving process keeps devices/ports the new container needs
		// (WDY-1818: /dev/video0 held for hours after replace).
		if task, taskErr := existing.Task(ctx, nil); taskErr == nil {
			if retiredMesh {
				if err := c.CNIDel(ctx, appID, containerName, fmt.Sprintf("/proc/%d/ns/net", task.Pid())); err != nil {
					return err
				}
			}
			// The container and NAN operation keys retain ownership while
			// graceful task exit waits outside the global metadata mutex.
			c.mu.Unlock()
			termErr := c.terminateReplacedTask(ctx, task, containerName, oldHadNAN, oldUsesFastRPC)
			c.mu.Lock()
			if termErr != nil {
				if oldUsesFastRPC {
					oldNPUTaskRetained = true
					return termErr
				}
				c.logger.Error("Failed to delete old task during replace; forcing runtime delete",
					zap.String("container_name", containerName),
					zap.Error(termErr))
				c.forceDeleteTask(ctx, containerName)
			}
		} else {
			if retiredMesh && !errdefs.IsNotFound(taskErr) {
				return fmt.Errorf("checking previous task before IPAM release: %w", taskErr)
			}
			if retiredMesh {
				if err := c.CNIDel(ctx, appID, containerName, networkSandboxPath(containerName)); err != nil {
					return err
				}
			}
			// Task may be orphaned (shim crashed). Force-delete via the task
			// service only when it is safe to use the legacy forced path.
			if err := c.recoverReplacedTaskLookup(ctx, containerName, oldUsesFastRPC, taskErr); err != nil {
				oldNPUTaskRetained = oldUsesFastRPC
				return err
			}
		}
		delErr := existing.Delete(ctx, containerd.WithSnapshotCleanup)
		if delErr != nil && errdefs.IsFailedPrecondition(delErr) {
			// A task exists again despite the kill above — most likely the
			// restart monitor's tick winning a race against suppressRestarts
			// (a tick already past its check when Suppress was called), or an
			// unrelated in-flight start. Kill it again and retry the delete
			// once rather than failing the whole replace outright.
			c.logger.Warn("Existing container still has a running task after kill; retrying",
				zap.String("container_name", containerName), zap.Error(delErr))
			if task, taskErr := existing.Task(ctx, nil); taskErr == nil {
				// The container and NAN operation keys retain ownership while
				// graceful task exit waits outside the global metadata mutex.
				c.mu.Unlock()
				termErr := c.terminateReplacedTask(ctx, task, containerName, oldHadNAN, oldUsesFastRPC)
				c.mu.Lock()
				if termErr != nil {
					if oldUsesFastRPC {
						oldNPUTaskRetained = true
						return termErr
					}
					// Mirror the first attempt's fallback above: if the
					// re-kill itself fails, fall back to force-deleting the
					// task via the runtime directly before retrying, rather
					// than retrying the container delete against a task we
					// know we failed to kill.
					c.logger.Error("Failed to kill racing task during replace retry; forcing runtime delete",
						zap.String("container_name", containerName), zap.Error(termErr))
					c.forceDeleteTask(ctx, containerName)
				}
			}
			delErr = existing.Delete(ctx, containerd.WithSnapshotCleanup)
		}
		if delErr != nil && !errdefs.IsNotFound(delErr) {
			return fmt.Errorf("deleting existing container %q during replace: %w", containerName, delErr)
		}
		if oldWorldGeneration != 0 && c.worldSocketProvider != nil {
			c.worldSocketProvider.Release(appID, serviceName, oldWorldGeneration)
		}
		if oldSpec != nil {
			c.cleanupAppSecretMount(oldSpec.Annotations[secretMountAnnotation])
		}
		// The old container's shares go before the new container's are made,
		// and on this goroutine, so the removal never races the new
		// container's CreateCameraShares for the same ID (Review Focus 1).
		// Outside c.mu, like the NAN release below: the share manager may be
		// busy with a sync, and other apps' lifecycle calls must not wait for
		// it. The container's lifecycle lock keeps this Remove before the
		// Create.
		if oldSharedCamera {
			c.mu.Unlock()
			c.removeCameraShares(containerName)
			c.mu.Lock()
		}
		if oldHadSystemAPI && c.systemAPISocketProvider != nil {
			c.systemAPISocketProvider.Release(appID, serviceName)
		}
		if oldHadData && c.dataSocketProvider != nil {
			c.dataSocketProvider.Release(appID, serviceName)
		}
		if oldHadNAN && !appCfg.HasEntitlement(appconfig.EntitlementNAN) {
			c.mu.Unlock()
			nanErr := c.releaseNANIfIdleLocked(ctx, appID)
			c.mu.Lock()
			if nanErr != nil {
				return fmt.Errorf("cleaning up removed nan entitlement: %w", nanErr)
			}
		}
		// Stop old D-Bus proxy if any.
		if c.proxyManager != nil {
			_ = c.proxyManager.Stop(containerName)
		}
		_ = c.avahiManager.Stop(containerName)
		replaceDuration = time.Since(phaseStarted)
	}
	if desiredNetworkIdentity != "" && reusedNetworkSandbox != nil {
		labels[labelKeyNetworkSandboxIP] = reusedNetworkSandbox.ip
	}

	if unpackAfterSwap {
		phaseStarted = time.Now()
		if err := c.UnpackImage(ctx, image, reportUnpack); err != nil {
			return fmt.Errorf("unpacking image %q: %w", imageName, err)
		}
		unpackDuration += time.Since(phaseStarted)
	}

	// Start D-Bus proxy if bluetooth entitlement is present. The returned
	// socket directory is keyed by containerName (which includes the service
	// name for multi-service apps), so it must be threaded through to the
	// bluetooth entitlement verbatim — reconstructing it from appID alone would
	// drop the service suffix and runc would fail with a missing bind-mount
	// source.
	var dbusProxyStarted bool
	var dbusProxySocketDir string
	if c.proxyManager != nil && hasBluetooth(appCfg) {
		dir, err := c.proxyManager.Start(ctx, containerName)
		if err != nil {
			return fmt.Errorf("starting D-Bus proxy for %q: %w", containerName, err)
		}
		dbusProxySocketDir = dir
		dbusProxyStarted = true
		defer func() {
			if dbusProxyStarted {
				_ = c.proxyManager.Stop(containerName)
			}
		}()
	}
	var avahiPrepared bool
	if hasAvahi(appCfg) {
		dir, err := c.avahiManager.Prepare(ctx, containerName)
		if err != nil {
			return fmt.Errorf("preparing avahi bridge for %q: %w", containerName, err)
		}
		avahiPrepared = true
		defer func() {
			if avahiPrepared {
				_ = c.avahiManager.Stop(containerName)
			}
		}()
		if dir != opts.AvahiProxySocketDir {
			return fmt.Errorf("prepared avahi proxy directory does not match validated mount")
		}
	}

	// The providers were checked before the swap.
	var worldSocketDir string
	worldRefOwned := false
	if worldEnabled {
		worldSocketDir, err = c.worldSocketProvider.EnsureAccess(appID, serviceName, worldDeployment, worldPublish, worldSubscribe)
		if err != nil {
			return fmt.Errorf("preparing world socket: %w", err)
		}
		worldRefOwned = true
		defer func() {
			if worldRefOwned {
				c.worldSocketProvider.Release(appID, serviceName, worldDeployment)
			}
		}()
		labels[worldDirectoryLabel] = worldSocketDir
		if err = localoci.ValidateWorldSocketDirectory(worldSocketDir); err != nil {
			return err
		}
		if err = c.validateWorldMount(labels); err != nil {
			return err
		}
	}

	var systemAPISocketDir string
	systemAPIRefOwned := false
	var dataSocketDir string
	dataRefOwned := false
	if appCfg.HasEntitlement(appconfig.EntitlementNotifications) {
		systemAPISocketDir, err = c.systemAPISocketProvider.Ensure(
			appID,
			serviceName,
			[]string{services.SystemAPICapabilityNotifications},
		)
		if err != nil {
			return fmt.Errorf("preparing app System API socket: %w", err)
		}
		systemAPIRefOwned = true
		defer func() {
			if systemAPIRefOwned {
				c.systemAPISocketProvider.Release(appID, serviceName)
			}
		}()
	}
	if appCfg.HasEntitlement(appconfig.EntitlementEpisodeWrite) {
		dataSocketDir, err = ensureDataSockets(c.dataSocketProvider, appID, serviceName, appCfg.Entitlements)
		if err != nil {
			return fmt.Errorf("preparing app data socket: %w", err)
		}
		dataRefOwned = true
		defer func() {
			if dataRefOwned {
				c.dataSocketProvider.Release(appID, serviceName)
			}
		}()
	}
	localoci.ApplyHostSockets(spec, &entCfg, localoci.ApplyOptions{
		DBusProxySocketDir: dbusProxySocketDir,
		WorldSocketDir:     worldSocketDir,
		SystemAPISocketDir: systemAPISocketDir,
		DataSocketDir:      dataSocketDir,
	})

	if primary != nil {
		if c.runningPrimary(ctx, appID, primaryPID) == nil {
			return fmt.Errorf("primary of app %q exited during deployment; restart the app group", appID)
		}
		// Hold the namespaces through create. Virtual services verify the
		// joined network again before starting their entrypoint.
		nsAnchors, err := localoci.JoinGroupNamespaces(spec, primaryPID, appCfg.Isolation)
		if err != nil {
			return fmt.Errorf("joining group namespaces: %w", err)
		}
		defer func() {
			for _, f := range nsAnchors {
				f.Close()
			}
		}()
	}

	// A retained namespace is injected only after the complete new runtime
	// configuration has been validated and matched against the old network
	// identity. runc will join this nsfs bind mount instead of creating a fresh
	// network namespace, so StartContainer can safely skip CNI DEL+ADD.
	if reusedNetworkSandbox != nil {
		if err := localoci.JoinNetworkNamespace(spec, reusedNetworkSandbox.path); err != nil {
			return fmt.Errorf("joining reusable network sandbox: %w", err)
		}
	}

	// SECURITY (WDY-1102): backstop against any mount whose source resolves into
	// containerd's runtime directory (the control socket is a host-escape vector).
	// Runs on the fully assembled spec — entitlement, host socket, shared-SHM,
	// and default mounts — immediately before it is handed to the runtime.
	if err := localoci.ValidateMounts(spec); err != nil {
		return err
	}

	// Serialize our custom OCI spec to JSON for WithSpecFromBytes.
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return fmt.Errorf("marshaling OCI spec: %w", err)
	}

	// Prefer the fresh writable rootfs PrepareImage created concurrently with
	// upload. Immutable layer snapshots are reused either way; consuming this
	// active snapshot moves the final snapshotter Prepare call off the replace
	// critical path. A prepared snapshot is single-use and has never backed a
	// task, so runtime filesystem mutations can never leak across deployments.
	snapshotKey := SnapshotKey(appID, serviceName)
	phaseStarted = time.Now()
	snapshotOpt := containerd.WithNewSnapshot(snapshotKey, image)
	var prepared *preparedSnapshot
	if diffIDs, rootErr := image.RootFS(ctx); rootErr == nil {
		prepared = c.takePreparedSnapshot(imageName, identity.ChainID(diffIDs).String())
		if prepared != nil {
			// The lease has a bounded expiration so an abandoned preparation
			// cannot pin storage forever. If GC already collected that snapshot,
			// discard the stale bookkeeping and retain the normal synchronous
			// WithNewSnapshot fallback selected above.
			if _, statErr := c.client.SnapshotService(c.snapshotter).Stat(ctx, prepared.key); statErr != nil {
				prepared.discard()
				prepared = nil
			} else {
				snapshotKey = prepared.key
				snapshotOpt = containerd.WithSnapshot(snapshotKey)
			}
		}
	}
	_, err = c.client.NewContainer(ctx, containerName,
		containerd.WithImage(image),
		containerd.WithSnapshotter(c.snapshotter),
		snapshotOpt,
		containerd.WithContainerLabels(labels),
		secretOption,
		streamOption,
		containerd.WithNewSpec(
			oci.WithSpecFromBytes(specJSON),
		),
	)
	if prepared != nil {
		if err != nil {
			prepared.discard()
		} else {
			prepared.releaseLease()
		}
	}
	if err != nil {
		return fmt.Errorf("creating container %q: %w", containerName, err)
	}
	nanLease.committed = true
	reusedNetworkSandboxCommitted = true
	snapshotDuration = time.Since(phaseStarted)

	// Container created successfully; keep its external socket resources running.
	dbusProxyStarted = false
	avahiPrepared = false
	worldRefOwned = false
	systemAPIRefOwned = false
	dataRefOwned = false

	report(&agentpb.CreateContainerProgress{Phase: agentpb.CreateContainerProgress_COMPLETE})

	createdFields := []zap.Field{
		zap.String("container_name", containerName),
		zap.String(logfields.AppID, appID),
		zap.String("image", imageName),
		zap.String("version", version),
	}
	if serviceName != "" {
		createdFields = append(createdFields, zap.String("service_name", serviceName))
	}
	c.logger.Info("Container created", createdFields...)
	c.logger.Info("Container create phase timings",
		zap.String("container_name", containerName),
		zap.String("snapshotter", c.snapshotter),
		zap.Bool("replaced_existing", replacedExisting),
		zap.Bool("image_was_unpacked", unpacked),
		zap.Duration("lock_wait", lockWait),
		zap.Duration("replace_existing", replaceDuration),
		zap.Duration("resolve_image", imageResolveDuration),
		zap.Duration("unpack_image", unpackDuration),
		zap.Duration("build_spec", specDuration),
		zap.Duration("prepare_snapshot_and_create", snapshotDuration),
		zap.Duration("total", time.Since(createStarted)),
	)

	// Cache services map for stop-order resolution and isolation mode for
	// StartContainer PID tracking. c.mu is already held for the full function
	// via defer c.mu.Unlock() above — no inner lock needed.
	if len(appCfg.Services) > 0 {
		if c.appServices == nil {
			c.appServices = make(map[string]map[string]*appconfig.ServiceConfig)
		}
		c.appServices[appID] = appCfg.Services
	}
	if c.appIsolation == nil {
		c.appIsolation = make(map[string]string)
	}
	// An empty value is authoritative too: a redeploy can remove isolation.
	// Hydration must not revive old sibling labels during group replacement.
	c.appIsolation[appID] = appCfg.Isolation

	// Make the new container's camera shares. It can take up to the share
	// manager's 2 s budget, so c.mu is let go of meanwhile; the container's
	// own lifecycle lock, held since the top, keeps its start (whose cover
	// needs the shares), stop and delete waiting until they exist. Not bound
	// to the request: the container exists now, and a share not made here is
	// never made, so its app would get the real cameras.
	if sharesCamera(labels) {
		c.mu.Unlock()
		c.createCameraShares(context.WithoutCancel(ctx), containerName, appID, labels)
		c.mu.Lock()
	}

	return nil
}

// applyNvidiaCDI loads the NVIDIA CDI spec (generated by nvidia-ctk at boot)
// and applies the driver's device nodes, library mounts, and environment
// variables to the OCI spec. This handles platform-specific paths (Orin Nano vs
// Thor, etc.).
//
// The messages below say "NVIDIA driver" rather than "GPU" because
// needsNvidiaCDI reaches here for a display entitlement as well as a gpu one:
// on a Jetson the EGL/GLES userspace a display app needs arrives through this
// same injection. A warning naming a GPU would send someone debugging a
// display-only app looking for an entitlement it never declared.
func (c *Client) applyNvidiaCDI(spec *localoci.Spec) error {
	cdiSpec, specPath, err := loadNvidiaCDISpec()
	if err != nil {
		// No nvidia-ctk-generated CDI spec. On Tegra/L4T this is expected when the
		// device's nvidia-container-toolkit predates `nvidia-ctk cdi generate`
		// (JetPack 5 / r35, toolkit ≤1.11). Fall back to the NVIDIA Container
		// Runtime CSV-mode file lists, which still ship on those images and list
		// the real libcuda.so.1 plus the Tegra iGPU device nodes (WDY-1716).
		if applied, csvErr := cdi.ApplyL4TCSV(spec); csvErr != nil {
			c.logger.Warn("L4T CSV fallback failed; NVIDIA driver mounts may be incomplete", zap.Error(csvErr))
		} else if applied > 0 {
			c.logger.Info("Applied L4T CSV NVIDIA driver provisioning (no CDI spec; nvidia-ctk predates CDI)",
				zap.Int("count", applied))
			return nil
		}
		c.logger.Warn("No NVIDIA CDI spec and no usable L4T CSV files; NVIDIA driver library mounts may be incomplete",
			zap.Error(err))
		return fmt.Errorf("no NVIDIA CDI spec and no usable L4T CSV files: %w", err)
	}

	return c.applyNvidiaCDISpec(spec, cdiSpec, specPath)
}

func (c *Client) applyNvidiaCDISpec(spec *localoci.Spec, cdiSpec *cdi.CDISpecification, specPath string) error {
	// nvidia-ctk in CSV mode generates a device named "all".
	// Try that first, then fall back to the first device in the spec.
	allErr := cdi.ApplyCDIDevice(spec, cdiSpec, "all")
	if allErr == nil {
		c.logger.Info("Applied NVIDIA CDI spec", zap.String("cdi_spec_path", specPath))
		return nil
	}
	// A provisioning error can follow partial edits. Only a missing name is
	// safe to retry with a different selection; otherwise preserve the cause
	// and avoid applying mounts or hooks twice.
	if !errors.Is(allErr, cdi.ErrDeviceNotFound) {
		return fmt.Errorf("applying NVIDIA CDI device %q from %s: %w", "all", specPath, allErr)
	}
	if len(cdiSpec.Devices) > 0 {
		first := cdiSpec.Devices[0].Name
		if firstErr := cdi.ApplyCDIDevice(spec, cdiSpec, first); firstErr == nil {
			c.logger.Info("Applied NVIDIA CDI device",
				zap.String("device", first), zap.String("cdi_spec_path", specPath))
			return nil
		} else if !errors.Is(firstErr, cdi.ErrDeviceNotFound) {
			// The named device exists but some of its nodes would not resolve.
			// Report that rather than the "all" lookup miss, which is the
			// expected outcome on a spec that names its devices individually.
			c.logger.Warn("NVIDIA CDI device could not be fully applied",
				zap.String("device", first), zap.String("cdi_spec_path", specPath), zap.Error(firstErr))
			return fmt.Errorf("applying NVIDIA CDI device %q from %s: %w", first, specPath, firstErr)
		}
	}
	c.logger.Warn("CDI spec found but no devices could be applied", zap.String("cdi_spec_path", specPath))
	return fmt.Errorf("CDI spec %s has no applicable device: %w", specPath, allErr)
}

// addMissingAcceleratorAccess is behind a var so tests can stand in for the
// host's accelerators.
var addMissingAcceleratorAccess = localoci.AddMissingAcceleratorAccess

// refreshAcceleratorAccessForStart re-resolves every host device number pinned
// in a GPU- or NPU-entitled container's stored spec, adds the accelerator access
// the host grants now and the spec lacks, persists the spec when either changed
// it, and refuses the start when a pinned device is gone.
//
// Metadata-only annotation upgrades and added access are best-effort: a failed
// write starts the app with the stored spec. Once the stored bindings are known
// to be wrong, a failed repair write must refuse the start rather than hand
// those bindings to the runtime.
//
// The refusal half is not best-effort. A device that no longer exists cannot be
// repaired, and starting the app regardless is what produces a crash loop whose
// exit code names nothing — see ErrDeviceUnavailable.
func (c *Client) refreshAcceleratorAccessForStart(ctx context.Context, container containerd.Container, appName string, labels map[string]string) error {
	appCfg := &appconfig.AppConfig{Entitlements: parseEntitlementsFromAnnotations(labels)}
	gpu, npu := appCfg.HasEntitlement(appconfig.EntitlementGPU), appCfg.HasEntitlement(appconfig.EntitlementNPU)
	if !gpu && !npu {
		return nil
	}

	info, err := container.Info(ctx)
	if err != nil {
		c.logger.Warn("Could not load container record to re-resolve accelerator device numbers; starting with the stored spec",
			zap.String("app_name", appName), zap.Error(err))
		return nil
	}
	if info.Spec == nil {
		return nil
	}

	var spec localoci.Spec
	if err := json.Unmarshal(info.Spec.GetValue(), &spec); err != nil {
		c.logger.Warn("Could not decode stored spec to re-resolve accelerator device numbers; starting with the stored spec",
			zap.String("app_name", appName), zap.Error(err))
		return nil
	}

	refresh := localoci.RefreshHostDeviceNumbers(&spec)

	// Do not persist a mixed generation when any required source is unresolved.

	if len(refresh.Errors) > 0 {
		return fmt.Errorf("resolving host devices for %s: %w", appName, errors.Join(refresh.Errors...))
	}

	if len(refresh.Missing) > 0 {
		// A device that is gone cannot be re-pointed, so the repair path ends
		// here and the preflight begins.
		c.logger.Warn("Refusing to start: container names host devices that no longer exist",
			zap.String("app_name", appName), zap.Strings("devices", refresh.Missing))
		return fmt.Errorf("%w: %s names %s, absent on this host",
			ErrDeviceUnavailable, appName, strings.Join(refresh.Missing, ", "))
	}

	granted := addMissingAcceleratorAccess(&spec, gpu, npu)
	runtimeMounts := 0
	if npu {
		// Every start: the transport may be staged only after the app was made.
		runtimeMounts = c.applyQualcommNPURuntime(&spec, false)
	}
	addedAccess := len(granted) > 0 || runtimeMounts > 0

	if !refresh.SpecModified() && !addedAccess {
		return nil
	}
	if perr := c.persistRefreshedSpec(ctx, container, info, &spec, appName, addedAccess); perr != nil {
		if refresh.Changed() {
			return fmt.Errorf("persisting required device repair for %s: %w", appName, perr)
		}
		c.logger.Warn("Could not persist refreshed accelerator access; starting with the stored spec",
			zap.String("app_name", appName), zap.Error(perr))
		return nil
	}
	if refresh.Changed() {
		c.logger.Info("Re-resolved stale host device numbers before start",
			zap.String("app_name", appName), zap.Strings("devices", refresh.Updated),
			zap.Strings("removed_legacy_devices", refresh.Removed))
	}
	if addedAccess {
		c.logger.Info("Granted accelerator access the container lacked",
			zap.String("app_name", appName), zap.Strings("devices", granted),
			zap.Int("runtime_mounts", runtimeMounts))
	}
	if !refresh.Changed() && !addedAccess {
		// One-time upgrade for a container created before pins were
		// recorded: its device entries now have explicit provenance.
		// Legacy cgroup-only bindings cannot be inferred from that list.
		c.logger.Info("Recorded pinned device paths for an existing container",
			zap.String("app_name", appName))
	}

	return nil
}

// persistRefreshedSpec writes a repaired spec back to the container record. The
// record is updated in place rather than through delete+recreate (as
// refreshSecondaryNamespaces does). Containerd accepts a spec update without
// replacing the container's snapshot. Any stale task is cleaned up later in
// startContainer, before NewTask consumes the repaired configuration.
func (c *Client) persistRefreshedSpec(ctx context.Context, container containerd.Container, info containers.Container, spec *localoci.Spec, appName string, grantedAccess bool) error {
	newSpecJSON, err := marshalRefreshedDeviceSpec(info.Spec.GetValue(), spec)
	if err == nil && grantedAccess {
		newSpecJSON, err = marshalGrantedAccessSpec(newSpecJSON, spec)
	}
	if err != nil {
		return fmt.Errorf("encoding refreshed spec for %q: %w", appName, err)
	}
	return c.persistSpecJSON(ctx, container, info, newSpecJSON)
}

// persistSpecJSON replaces the stored spec of a container that has no task
// yet. A field mask preserves labels/snapshot metadata updated by another
// lifecycle operation since Info was read.
func (c *Client) persistSpecJSON(ctx context.Context, container containerd.Container, info containers.Container, specJSON []byte) error {
	_, err := c.client.ContainerService().Update(ctx, containers.Container{
		ID: container.ID(), Spec: &anypb.Any{TypeUrl: info.Spec.GetTypeUrl(), Value: specJSON},
	}, "spec")
	return err
}

// HasGPUEntitlement implements services.GPUDeviceReporter. It reads the
// entitlements from the container's own labels (written at create time), so it
// answers for a container that is currently down — which is exactly when the
// monitor asks.
func (c *Client) HasGPUEntitlement(ctx context.Context, appName string) (bool, error) {
	ctx = c.withNamespace(ctx)
	container, err := c.client.LoadContainer(ctx, appName)
	if err != nil {
		return false, err
	}
	labels, err := container.Labels(ctx)
	if err != nil {
		return false, err
	}
	return hasGPUEntitlement(parseEntitlementsFromAnnotations(labels)), nil
}

// hasGPUEntitlement reports whether a gpu entitlement is present.
func hasGPUEntitlement(ents []appconfig.Entitlement) bool {
	for _, e := range ents {
		if e.Type == appconfig.EntitlementGPU {
			return true
		}
	}
	return false
}

func (c *Client) StartContainer(ctx context.Context, appName, postStartAgentCommand string, restartPolicy *agentpb.RestartPolicy) (<-chan services.ContainerOutput, error) {
	return c.startContainer(ctx, appName, nil, postStartAgentCommand, restartPolicy)
}

// startContainer is the single task-start implementation for both streaming
// starts and starts with attached stdin. Keeping network sandbox validation and
// lifecycle serialization here prevents AttachContainer from bypassing CNI
// CHECK or racing an ordinary start while c.mu is released for external work.
func (c *Client) startContainer(ctx context.Context, appName string, stdin io.Reader, postStartAgentCommand string, restartPolicy *agentpb.RestartPolicy) (<-chan services.ContainerOutput, error) {
	startStarted := time.Now()
	// Accept both "appID" and "appID_serviceName" forms. ParseContainerName
	// validates both components so a crafted value cannot reach the label filter
	// in the containersForApp fallback path (SOC2-CC6, ISO27001-A.8).
	appID, serviceName, err := ParseContainerName(appName)
	if err != nil {
		return nil, fmt.Errorf("StartContainer: invalid app name: %w", err)
	}
	unlockNetwork := c.lockNetworkOperation(appName)
	defer unlockNetwork()
	if err := c.checkSketchBeforeStart(ctx, appName, appID); err != nil {
		return nil, err
	}
	// Hold c.mu for the initial container/metadata snapshot. It is released for
	// sandbox health checks and CNI cleanup, then reacquired around NewTask so a
	// concurrent DeleteContainer cannot remove the container between the final
	// stop-state check and task creation (TOCTOU, SOC2-CC6).
	lockStarted := time.Now()
	c.mu.Lock()
	lockWait := time.Since(lockStarted)
	var resolveDuration, staleTaskDuration, newTaskDuration, waitDuration, runtimeStartDuration, netnsAnchorDuration time.Duration
	var cniDeleteDuration, cniAddDuration, networkFinalizeDuration, cameraShareCoverDuration time.Duration
	muHeld := true
	defer func() {
		if muHeld {
			c.mu.Unlock()
		}
	}()
	ctx = c.withNamespace(ctx)
	if c.appStopping[appID] {
		return nil, fmt.Errorf("%w: %q", errAppStopping, appID)
	}
	if c.hostShutdown.Load() {
		return nil, fmt.Errorf("starting %q: %w", appName, errHostShuttingDown)
	}

	// Start streams one container's output, so a bare appID naming a group is
	// an error here rather than a fan-out.
	phaseStarted := time.Now()
	ctrs, _, _, err := c.resolveTargets(ctx, appName)
	if err != nil {
		return nil, fmt.Errorf("loading container %q: %w", appName, err)
	}
	if len(ctrs) > 1 {
		return nil, fmt.Errorf("app %q has multiple service containers; use the full container name (appID_serviceName) to start a specific service", appName)
	}
	container := ctrs[0]
	if container.ID() != appName {
		// A bare app alias may resolve to its sole service. Take that
		// container's lifecycle lock before any preparation or output ownership
		// change, matching recovery and direct service starts. Drop c.mu first:
		// an operation holding the canonical lock may need the global mutex.
		c.mu.Unlock()
		muHeld = false
		return c.startContainer(ctx, container.ID(), stdin, postStartAgentCommand, restartPolicy)
	}

	// Name parsing is ambiguous for multi-service containers because '_' is
	// also legal inside appIDs: "app_talker" parses as a bare appID, which
	// would key the group bookkeeping below (isolation mode, primary PID for
	// namespace joins, CNI per-service records) under the wrong identity.
	// The labels written at create time are authoritative — prefer them,
	// re-validating since labels are external state (SOC2-CC6, NIST-SI-10).
	var containerLabels map[string]string
	if labels, lerr := container.Labels(ctx); lerr == nil {
		containerLabels = labels
		if id := labels[labelKeyAppID]; id != "" && appconfig.ValidateAppID(id) == nil {
			svc := labels[labelKeyServiceName]
			if svc == "" || appconfig.ValidateServiceName(svc) == nil {
				appID, serviceName = id, svc
			}
		}
		// Defensive rehydrate: covers StartContainer calls not preceded by
		// ListBootContainers (e.g. a direct restart of a single container).
		// c.mu is already held here (muHeld), so use the lock-free core.
		c.hydrateIsolationLocked(appID, labels)
	} else {
		return nil, fmt.Errorf("reading container labels before start: %w", lerr)
	}
	if stdin != nil {
		if err := entitlementRoleError(ctx, &appconfig.AppConfig{Entitlements: parseEntitlementsFromAnnotations(containerLabels)}); err != nil {
			return nil, err
		}
	}
	if err := c.validateWorldMount(containerLabels); err != nil {
		return nil, err
	}
	// The parsed name above can be ambiguous when app IDs contain underscores;
	// repeat the check after authoritative labels resolve the actual app ID.
	// Since StopContainer sets appStopping while holding this same mutex, a
	// start is either fully ordered before the stop snapshot or rejected here.
	if c.appStopping[appID] {
		return nil, fmt.Errorf("%w: %q", errAppStopping, appID)
	}
	isolation := c.getIsolation(appID)
	// A new attempt supersedes the previous run even if its preparation or
	// runtime start fails. A delayed old exit must not overwrite did-not-start
	// diagnostics or close logs opened for this attempt.
	c.forgetTaskOutput(appName, nil)

	// Resources created under /run disappear across reboot even though
	// containerd preserves the container and its OCI spec. If this start fails
	// after recreating a proxy, release it again unless the complete start
	// lifecycle (including network setup) succeeds below.
	dbusProxyStartedForTask := false
	avahiStartedForTask := false
	dbusProxyContainerName := container.ID()
	defer func() {
		if dbusProxyStartedForTask && c.proxyManager != nil {
			_ = c.proxyManager.Stop(dbusProxyContainerName)
		}
		if avahiStartedForTask && c.avahiManager != nil {
			_ = c.avahiManager.Stop(dbusProxyContainerName)
		}
	}()

	// Sandbox verification can self-exec CNI CHECK, query netlink, and tear down
	// mounts/IPAM. None of that may run under the global client mutex; the keyed
	// network-operation lock above still serializes this container's lifecycle.
	muHeld = false
	c.mu.Unlock()
	if err := c.checkHostPorts(ctx, appID, parseEntitlementsFromAnnotations(containerLabels)); err != nil {
		return nil, err
	}
	if hasNANEntitlement(parseEntitlementsFromAnnotations(containerLabels)) {
		unlockNAN := c.lockNANOperation(appID)
		defer unlockNAN()
	}
	// Failed restart preparation/NewTask must not leave an idle app NDI.
	// Cleanup executes outside the global map mutex, while the app lock stays held.
	nanStartLease := nanCreateLease{client: c, ctx: ctx, appID: appID}
	defer func() {
		if muHeld {
			c.mu.Unlock()
			muHeld = false
		}
		nanStartLease.finishStart()
	}()

	// OS-update resilience for NVIDIA driver files: the stored spec bind-mounts
	// each one by the exact name it had when the container was created, and an
	// OS update renames them. Bring the spec in line with the host's current
	// list before anything below reads it, so that later steps which write the
	// spec back carry the refreshed mounts instead of overwriting them.
	c.refreshNvidiaCDIForStart(ctx, container, appName, containerLabels)

	// Reboot resilience for wendy-managed DNS files: host-network and meshed
	// containers bind-mount /etc/resolv.conf from tmpfs paths written once at
	// CreateContainerWithProgress time. containerd persists the container/spec
	// across a reboot but /run does not survive it, and
	// ReconcileBootContainers reaches this function directly (never
	// CreateContainer) to bring surviving containers back — so the source
	// must be recreated here, before container.NewTask below processes the
	// spec's mounts, or the runtime's bind mount fails and the container never
	// starts again. The gates are the exact persisted resolv.conf mount sources,
	// Bluetooth mount, and serial device mounts, so a Spec load failure just
	// skips the recovery hooks (NewTask will report an invalid stored spec).
	storedSpec, storedSpecErr := container.Spec(ctx)
	if containerLabels[labelSharedVirtualNetwork] == "true" {
		// An explicit group stop/start also gives the owner a new PID.
		primary, pid, err := c.sharedPrimary(ctx, appID, appName)
		if err != nil {
			return nil, err
		}
		if primary == nil {
			return nil, fmt.Errorf("service %q requires its virtual network owner to be running; start the app group", serviceName)
		}
		if err := refreshGroupJoin(ctx, container, storedSpec, pid, isolation); err != nil {
			return nil, fmt.Errorf("refreshing shared namespaces for %q: %w", appName, err)
		}
	}
	if storedSpecErr == nil {
		// Managed virtual robot VMs may use legacy netfilter kernels. Prepare their
		// fixed firewall modules on the host before the confined bootstrap;
		// this path also runs after VM reboot and never holds c.mu.
		if err := prepareGo2KernelModulesForStart(ctx, containerLabels, storedSpec); err != nil {
			return nil, fmt.Errorf("preparing managed robot kernel support: %w", err)
		}
		c.recreateHostResolvConfForStart(storedSpec.Mounts)
		c.recreateMeshResolvConfForStart(storedSpec.Mounts)
		c.recreateServiceHostsForStart(ctx, storedSpec.Mounts)

		started, proxyErr := c.ensureDBusProxyForStart(ctx, dbusProxyContainerName, storedSpec.Mounts)
		if proxyErr != nil {
			return nil, proxyErr
		}
		dbusProxyStartedForTask = started
		avahiRestored, avahiErr := c.ensureAvahiForStart(ctx, dbusProxyContainerName, storedSpec.Mounts)
		if avahiErr != nil {
			return nil, avahiErr
		}
		avahiStartedForTask = avahiRestored

		identities, identityErr := decodeSerialIdentities(containerLabels[labelKeySerialIdentities])
		if identityErr != nil {
			return nil, fmt.Errorf("loading serial device identities for %q: %w", appName, identityErr)
		}
		changed, serialErr := refreshSerialMountsForStart(storedSpec, identities)
		if serialErr != nil {
			return nil, fmt.Errorf("refreshing serial devices for %q: %w", appName, serialErr)
		}
		policyChanged := c.applyAppResourcePolicy(storedSpec, appID, serviceName)
		if changed || policyChanged {
			if updateErr := container.Update(ctx, withUpdatedContainerSpec(storedSpec)); updateErr != nil {
				if changed {
					return nil, fmt.Errorf("persisting refreshed serial devices for %q: %w", appName, updateErr)
				}
				// The task starts from the saved spec, in its old cgroup.
				c.logger.Warn("could not save the app resource policy",
					zap.String("app_name", appName), zap.Error(updateErr))
			}
		}
	} else {
		c.logger.Warn("could not load container spec to recreate managed start resources",
			zap.String("app_name", appName), zap.Error(storedSpecErr))
	}

	// Same class of problem as the resolv.conf hook above, for device numbers:
	// the spec pins the major/minor pairs the host had when the container was
	// created, and several of the majors an accelerator depends on — Jetson's
	// nvgpu and nvidia-uvm nodes, AMD's /dev/kfd — are allocated dynamically at
	// module load. Qualcomm FastRPC misc minors can also change across boots.
	// These numbers are stable for a registration rather than for the life of a
	// container definition. Re-resolve them here, before NewTask consumes the
	// spec, so a container whose numbers have gone stale is repaired by an
	// ordinary restart instead of needing a reboot or a redeploy.
	//
	// Which pins are repaired is decided by the spec itself (every site that
	// writes an exact pair records the path it came from), so this covers both
	// the GPU's own device entries and the bind-mounted, cgroup-only pins that
	// AMD compute, i2c and serial use. Which containers are refreshed is still
	// gated on a GPU or NPU entitlement here, and those also gain the
	// accelerator access the host offers now and their spec lacks.
	if devErr := c.refreshAcceleratorAccessForStart(ctx, container, appName, containerLabels); devErr != nil {
		// Preflight: the app declared hardware this host no longer has. Starting
		// anyway produces a container that runs, fails inside the vendor runtime,
		// and crash-loops with an exit code that names nothing — the failure mode
		// this refuses to create. The monitor retries on its usual backoff, so a
		// device that comes back (a driver finishing its load, a re-probe) still
		// recovers with nobody involved.
		c.recordStartFailure(ctx, appName, devErr)
		return nil, devErr
	}

	// Resolve network policy before NewTask. A sandbox is reusable only when
	// both its health/identity checks pass and the stored OCI spec explicitly
	// joins its bind mount. The second condition prevents skipping CNI for a
	// legacy/private spec that would start in an unrelated fresh namespace.
	entitlements := networkWiringEntitlements(containerLabels)
	nanTaskAppID := ""
	if hasNANEntitlement(entitlements) {
		nanTaskAppID = appID
		nanStartLease.attempted = true
		if storedSpecErr != nil {
			return nil, fmt.Errorf("nan entitlement needs a readable container spec: %w", storedSpecErr)
		}
		// A restart can win the old exit callback. Retire only an idle app's
		// previous NDI before preparing the new task's interface.
		if nanErr := c.releaseNANIfIdleLocked(ctx, appID); nanErr != nil {
			return nil, fmt.Errorf("cleaning stale nan entitlement before start: %w", nanErr)
		}
		if _, nanErr := prepareNANEntitlement(ctx, appID); nanErr != nil {
			return nil, fmt.Errorf("preparing nan entitlement before start: %w", nanErr)
		}
	}
	needsBridge := needsCNIBridgeWiring(isolation, serviceName, entitlements)
	identity, retainsBridge := networkIdentityFromLabels(containerLabels)
	var reusedNetworkSandbox *networkSandbox
	if retainsBridge {
		if candidate, ok := c.reusableNetworkSandbox(ctx, appName, identity); ok &&
			runtimeSpecJoinsNetworkSandbox(storedSpec, candidate.path) {
			reusedNetworkSandbox = candidate
		} else if candidate, ok := c.recoverNetworkSandbox(ctx, container, identity, containerLabels, storedSpec); ok {
			reusedNetworkSandbox = candidate
		} else {
			c.destroyNetworkSandbox(ctx, appName)
			c.purgePersistedNetworkSandbox(ctx, container, containerLabels, storedSpec)
			if containerLabels[labelKeyNetworkSandboxIP] != "" || runtimeSpecHasNetworkNamespacePath(storedSpec) {
				if err := c.persistNetworkNamespace(ctx, container, "", identity, ""); err != nil {
					return nil, fmt.Errorf("clearing stale reusable network namespace for %q: %w", appName, err)
				}
			}
		}
	} else {
		c.mu.Lock()
		previousIP := c.serviceIPs[appID][serviceName]
		c.mu.Unlock()
		if err := c.retireMeshNetwork(appName, containerLabels, previousIP); err != nil {
			return nil, fmt.Errorf("retiring previous app network before start: %w", err)
		}
		c.mu.Lock()
		c.forgetRetiredMeshIP(containerLabels)
		c.mu.Unlock()
		// Host/shared namespaces are never eligible, even if stale process
		// memory claims a sandbox exists for this name.
		c.destroyNetworkSandbox(ctx, appName)
		c.purgePersistedNetworkSandbox(ctx, container, containerLabels, storedSpec)
		if containerLabels[labelSharedVirtualNetwork] != "true" && (containerLabels[labelKeyNetworkSandboxIP] != "" || runtimeSpecHasNetworkNamespacePath(storedSpec)) {
			if err := c.persistNetworkNamespace(ctx, container, "", "", ""); err != nil {
				return nil, fmt.Errorf("clearing ineligible reusable network namespace for %q: %w", appName, err)
			}
		}
	}

	// Re-enter the narrow task-creation critical section after all potentially
	// slow sandbox validation and cleanup. StopContainer publishes appStopping
	// under this mutex, so a stop that won the unlocked interval fails closed.
	c.mu.Lock()
	muHeld = true
	if c.appStopping[appID] {
		return nil, fmt.Errorf("%w: %q", errAppStopping, appID)
	}
	// Host shutdown lists tasks without this mutex, so a start already past
	// this check can still be missed; the agent sweeps again for it.
	if c.hostShutdown.Load() {
		return nil, fmt.Errorf("starting %q: %w", appName, errHostShuttingDown)
	}

	if restartPolicy != nil {
		if err := c.applyRestartPolicyLabel(ctx, container, restartPolicy); err != nil {
			return nil, fmt.Errorf("updating restart policy for %q: %w", appName, err)
		}
	}
	resolveDuration = time.Since(phaseStarted)

	// Clean up any stale task from a previous run.
	phaseStarted = time.Now()
	// A crashed task may have left a published host port behind while the
	// restart monitor prepares its replacement. Revoke it before deleting the
	// stale task; the new task claims ports only after network setup succeeds.
	meshIngressRun := c.beginMeshIngressRun(appName)
	meshIngressStarted := false
	defer func() {
		if !meshIngressStarted {
			c.releaseMeshIngressRun(appName, meshIngressRun)
		}
	}()
	// Keep any runtime/shim wait outside the global container map lock.
	muHeld = false
	c.mu.Unlock()
	staleErr := c.deleteStaleTask(ctx, container, appName)
	c.mu.Lock()
	muHeld = true
	if c.appStopping[appID] {
		return nil, fmt.Errorf("%w: %q", errAppStopping, appID)
	}
	if err := staleErr; err != nil {
		// A STOPPED task can leave a live shim. Do not race NewTask against an
		// incomplete delete; report a recoverable start error so the monitor
		// retries once containerd or its shim responds again.
		c.recordStartFailure(ctx, appName, err)
		return nil, fmt.Errorf("cleaning stale task for %q: %w", appName, err)
	}
	staleTaskDuration = time.Since(phaseStarted)
	// With its old task gone the service is down. It leaves the hosts file
	// here, before the CNI DEL further down releases its old address.
	c.dropServiceAddressLocked(ctx, appName, containerLabels)
	secretDir, err := c.prepareAppSecrets(ctx, container)
	if err != nil {
		return nil, fmt.Errorf("preparing app secrets: %w", err)
	}
	secretsStarted := false
	defer func() {
		if !secretsStarted {
			c.cleanupAppSecretMount(secretDir)
		}
	}()

	// The task's IO pipeline must live as long as the task, not the RPC that
	// started it: containerd's fifo package closes the FIFO fds when the
	// creation context is canceled. Bound to the request context, a client
	// disconnect (e.g. `wendy run --detach` returning) would orphan the
	// container's stdout — the FIFO fills and the app blocks on its next
	// write, freezing it minutes to hours later.
	taskCtx := c.withNamespace(context.Background())

	// Create pipes for stdout/stderr capture.
	stdoutR, stdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()

	// Create a new task with pipe-based stdio for programmatic capture.
	phaseStarted = time.Now()
	task, err := container.NewTask(taskCtx, cio.NewCreator(cio.WithStreams(stdin, stdoutW, stderrW)))
	if err != nil {
		if errdefs.IsAlreadyExists(err) {
			// Orphaned task: exists in the containerd runtime but container.Task()
			// can't load it. Force-delete via the task service, then recreate the
			// container and retry.
			c.logger.Warn("Orphaned task detected, force-deleting and recreating container", zap.String("app_name", appName))
			c.forceDeleteTask(ctx, appName)
			if rerr := c.recreateContainer(ctx, container, appName); rerr != nil {
				c.logger.Error("Failed to recreate container", zap.Error(rerr))
			} else {
				container, err = c.client.LoadContainer(ctx, appName)
				if err == nil && stdin != nil {
					err = roleMayDrive(ctx, container)
				}
				if err == nil {
					task, err = container.NewTask(taskCtx, cio.NewCreator(cio.WithStreams(stdin, stdoutW, stderrW)))
				}
			}
		}
		if err != nil {
			stdoutR.Close()
			stdoutW.Close()
			stderrR.Close()
			stderrW.Close()
			c.recordStartFailure(ctx, appName, err)
			return nil, fmt.Errorf("creating task for %q: %w", appName, err)
		}
	}
	newTaskDuration = time.Since(phaseStarted)

	// Set up the wait channel before starting. Uses taskCtx so the exit
	// monitor — and with it the output pipeline — survives client disconnect.
	phaseStarted = time.Now()
	exitStatusCh, err := task.Wait(taskCtx)
	if err != nil {
		muHeld = false
		c.mu.Unlock()
		return nil, c.failTaskStart(taskCtx, task, appName, fmt.Errorf("waiting on task for %q: %w", appName, err), stdoutR, stderrR, stdoutW, stderrW)
	}
	waitDuration = time.Since(phaseStarted)

	// NewTask creates the init process and its namespaces, but the runtime holds
	// the entrypoint until Start. Configure all networking while it is held:
	// applications must see their address, routes, DNS and private Avahi on entry.
	taskStarted := false
	failPreparedTask := func(cause error) error {
		if muHeld {
			c.mu.Unlock()
			muHeld = false
		}
		return c.failTaskStart(taskCtx, task, appName, cause, stdoutR, stderrR, stdoutW, stderrW)
	}

	// Entitlements are read back from the container's own labels (written at
	// create time via wendyLabels/BuildEntitlementAnnotations) rather than
	// threaded through as a parameter, since StartContainer is only given an
	// app/container name by its callers. Needed up front (before the netns
	// anchor below), because needsCNIBridgeWiring must also recognise a
	// single-service "bridge"-mode app, which isolation+serviceName alone
	// cannot detect (unlike a multi-service isolated app service).
	phaseStarted = time.Now()
	// Anchor the network namespace with an open fd BEFORE releasing the mutex.
	// This eliminates the TOCTOU race where a concurrent StopContainer could
	// recycle the PID between mutex release and CNI ADD, causing the plugin to
	// operate on the wrong process's netns (SOC2-CC6, NIST-SC-7, ISO27001-A.8).
	var netnsRef *os.File
	if needsBridge && reusedNetworkSandbox == nil {
		nsPath := fmt.Sprintf("/proc/%d/ns/net", task.Pid())
		netnsRef, err = os.Open(nsPath)
		if err != nil {
			return nil, failPreparedTask(fmt.Errorf("anchoring network namespace for app %q: %w", appID, err))
		}
	}
	netnsAnchored := netnsRef != nil
	netnsAnchorDuration = time.Since(phaseStarted)

	// Release the mutex before launching the streaming goroutine, which does
	// not need it (it only reads from pipes).
	muHeld = false
	c.mu.Unlock()

	// CNI ADD for containers that need bridge wiring — see needsCNIBridgeWiring
	// for the two cases this covers: multi-service isolated app services
	// (assign IP, then update /etc/hosts below) and single-service
	// "bridge"-mode apps (assign IP for NAT egress only; no /etc/hosts, since
	// there are no sibling services to resolve). Both share this block rather
	// than duplicating it (specs/2026-07-05-network-bridge-default-design.md).
	// bindNetnsForCNI creates a stable bind-mount under /run/wendy/netns/ so
	// CNI_NETNS is a real filesystem path as required by the CNI spec — not a
	// /proc/self/fd/<n> reference that third-party CNI plugins may not honour.
	// It also closes the fd (the bind-mount anchors the namespace independently).
	// On Linux the bind-mount is used; on other platforms the fd path is the fallback.
	if reusedNetworkSandbox != nil {
		// Mandatory for both in-memory reuse and restart recovery: neither path
		// may skip this pre-start task<->namespace binding check.
		if !taskUsesNetworkSandbox(reusedNetworkSandbox.path, task.Pid()) {
			c.destroyNetworkSandbox(ctx, appName)
			return nil, failPreparedTask(fmt.Errorf("reusable network sandbox validation failed for app %q before task start", appID))
		}
		if needsPeerNetwork(isolation, entitlements) {
			if ent, ok := findMeshEntitlement(entitlements); ok {
				if err := c.applyMeshIngressPorts(appName, appID, reusedNetworkSandbox.path, reusedNetworkSandbox.ip, ent.Ports); err != nil {
					return nil, failPreparedTask(fmt.Errorf("wendy net ingress setup failed for reused sandbox %q: %w", appName, err))
				}
				if err := hostnetwork.AddMeshUDPIntercept(reusedNetworkSandbox.ip, ent.ServiceCIDR, appName, mesh.UDPProxyPort); err != nil {
					return nil, failPreparedTask(fmt.Errorf("net UDP redirect setup failed for reused sandbox %q: %w", appName, err))
				}
				if err := c.claimMeshSource(appName, appID, reusedNetworkSandbox.ip, ent.ServiceCIDR); err != nil {
					return nil, failPreparedTask(fmt.Errorf("net source attribution failed for reused sandbox %q: %w", appName, err))
				}
			}
		}
		c.logger.Info("Reused CNI network sandbox",
			zap.String(logfields.AppID, appID),
			zap.String("container_id", appName),
			zap.String("ip", reusedNetworkSandbox.ip))
	} else if needsBridge && netnsRef != nil {
		netnsPath, cleanupNetns, persistentNetns := bindNetnsForCNI(appName, netnsRef)
		bridgeDNSHealthy := !retainsBridge
		// Release any stale host-local IPAM reservation for this container ID
		// before ADD (WDY-1834). The CNI allocation is keyed by container ID
		// (== appName, which is stable across restart/redeploy), and
		// deleteStaleTask above removes the old containerd task but NOT the CNI
		// reservation. A previous teardown can be skipped entirely — the health
		// monitor's restartSingle path calls StartContainer with no intervening
		// stopOne/CNIDel — or fail (a bridge-plugin DEL error leaves the
		// host-local allocation behind). Either way the next ADD for the same
		// container ID collides with "duplicate allocation is not allowed",
		// leaving the container with no mesh netns: its resolv.conf gateway is
		// unreachable (DNS "Temporary failure in name resolution") and the
		// ingress DNAT points at an IP nothing answers on ("no route to host").
		// CNIDel is idempotent and best-effort — a no-op on a clean first deploy
		// (the fresh netns has no eth0 to remove and host-local has no
		// reservation for this ID) — so a pre-ADD DEL makes ADD collision-proof
		// no matter how the previous instance was (or wasn't) torn down.
		phaseStarted = time.Now()
		if delErr := c.CNIDel(ctx, appID, appName, netnsPath); delErr != nil {
			c.logger.Warn("CNI DEL before ADD (stale-allocation reclaim) failed (non-fatal)",
				zap.String(logfields.AppID, appID), zap.Error(delErr))
		}
		cniDeleteDuration = time.Since(phaseStarted)
		phaseStarted = time.Now()
		ip, cniResult, cniErr := c.CNIAdd(ctx, appID, appName, netnsPath, needsInternetDefaultRoute(entitlements))
		cniAddDuration = time.Since(phaseStarted)
		if cniErr != nil {
			// Roll back any partial state the failed ADD left behind (e.g. a
			// host-local IPAM allocation recorded before a later step, such as
			// installing iptables rules, failed) — without this, the IPAM
			// allocation for this exact container ID leaks and every future
			// CNI ADD for the same appID/serviceName fails with "duplicate
			// allocation is not allowed" until an agent restart or a renamed
			// appID sidesteps it (found via repeated RemoteCam redeploy cycles).
			// Best-effort: DEL is itself idempotent/safe against a partial or
			// absent ADD, so a DEL failure here is logged, not fatal.
			if delErr := rollbackCNIAdd(ctx, 10*time.Second, func(cleanupCtx context.Context) error {
				return c.cniDelChecked(cleanupCtx, appID, appName, netnsPath)
			}); delErr != nil {
				c.logger.Warn("CNI DEL rollback after failed ADD also failed (non-fatal)",
					zap.String(logfields.AppID, appID), zap.Error(delErr))
			}
			cleanupNetns()
			c.logger.Error("CNI ADD failed", zap.String(logfields.AppID, appID), zap.Error(cniErr))
			return nil, failPreparedTask(fmt.Errorf("CNI ADD failed for app %q: %w", appID, cniErr))
		} else {
			phaseStarted = time.Now()
			// netnsPath (the bind-mount) must stay mounted through mesh egress
			// setup below, which needs a live netns to install the service-CIDR
			// route via nsenter (SetMeshRoute). Until every subsequent setup step
			// succeeds, a deferred rollback releases both IPAM and the bind mount.
			keepNetns := false
			defer func() {
				if !taskStarted {
					// A registered sandbox is still provisional until the runtime
					// releases the entrypoint. Retire its persisted join path too.
					if keepNetns {
						if err := rollbackCNIAdd(ctx, 10*time.Second, func(cleanupCtx context.Context) error {
							c.destroyNetworkSandbox(cleanupCtx, appName)
							return c.persistNetworkNamespace(cleanupCtx, container, "", identity, "")
						}); err != nil {
							c.logger.Warn("Could not finish prepared bridge sandbox rollback", zap.String("container_id", appName), zap.Error(err))
						}
					} else {
						if err := c.rollbackPreparedNetwork(ctx, appName, containerLabels, ip, func(cleanupCtx context.Context) error {
							return c.cniDelChecked(cleanupCtx, appID, appName, netnsPath)
						}); err != nil {
							c.logger.Error("App network rollback incomplete; retry ownership must be verified", zap.String("container_id", appName), zap.Error(err))
							cleanupNetns()
							return
						}
						cleanupNetns()
					}
					c.mu.Lock()
					c.forgetRetiredMeshIP(containerLabels)
					delete(c.serviceIPs[appID], serviceName)
					if serviceName != "" {
						if path, err := safeJoin("/run/wendy/hosts", appID); err == nil {
							_ = c.publishServiceHostsLocked(context.WithoutCancel(ctx), appID, path, false)
						}
					}
					c.mu.Unlock()
				} else if !keepNetns {
					cleanupNetns()
				}
			}()

			// Sibling service names resolve through the shared hosts file.
			// The keyed lifecycle lock serializes per-container stop/delete;
			// whole-app stop also publishes appStopping, checked before Start.

			if serviceName != "" {
				c.mu.Lock()
				// Guard against a concurrent StopContainer that may have deleted
				// c.appIsolation[appID] during the window between CNI ADD and this
				// re-lock. If the app is already gone, discard the IP silently rather
				// than writing stale state (SOC2-CC6, NIST-SI-16, ISO27001-A.8).
				if _, loaded := c.appIsolation[appID]; !loaded {
					c.mu.Unlock()
					c.logger.Warn("CNI ADD: app already stopped before IP could be recorded, discarding IP",
						zap.String(logfields.AppID, appID), zap.String("ip", ip))
					return nil, failPreparedTask(fmt.Errorf("app %q stopped during CNI ADD; container not started", appID))
				}
				c.recordServiceIP(appID, serviceName, ip)
				hostsPath, pathErr := safeJoin("/run/wendy/hosts", appID)
				if pathErr != nil {
					// Hard error: a validated appID must never produce an unsafe path.
					// Remove the just-recorded IP so it cannot pollute future writeHostsFile
					// calls for the same appID (SOC2-CC6, ISO27001-A.8, NIST-SI-10).
					if c.serviceIPs != nil {
						delete(c.serviceIPs[appID], serviceName)
					}
					c.logger.Error("security: appID produces unsafe hosts path",
						zap.String(logfields.AppID, appID), zap.Error(pathErr))
					c.mu.Unlock()
					return nil, failPreparedTask(fmt.Errorf("security: appID %q produces unsafe hosts path: %w", appID, pathErr))
				}
				_ = c.publishServiceHostsLocked(ctx, appID, hostsPath, false)
				c.mu.Unlock()
			} else if _, ok := findMeshEntitlement(entitlements); ok {
				// Single-service mesh app (serviceName == ""): record the
				// CNI-assigned IP under the empty service key so
				// teardownMeshEgress (stopOne/deleteOne) can find it to remove
				// this container's ingress port-forward. No sibling services
				// means no /etc/hosts and no isolated-group guard (WDY-1853).
				c.mu.Lock()
				c.recordServiceIP(appID, serviceName, ip)
				c.mu.Unlock()
			}

			if needsInternetDefaultRoute(entitlements) {
				gw, err := meshGateway(appID)
				if err != nil {
					return nil, failPreparedTask(err)
				}
				if err := c.refreshInternetDNS(appName, netnsPath, gw); err != nil {
					return nil, failPreparedTask(err)
				}
			}
			if _, bridge := findBridgeEntitlement(entitlements); bridge {
				gw, err := meshGateway(appID)
				if err != nil {
					return nil, failPreparedTask(err)
				}
				bridgeDNSHealthy = c.ensureMeshDNS(appName, gw)
				if !bridgeDNSHealthy {
					return nil, failPreparedTask(fmt.Errorf("bridge DNS setup failed for app %q", appID))
				}
			}

			// Mesh egress (fail-closed): a container with the network/mesh
			// entitlement must never start believing it has mesh egress it
			// does not actually have. applyMeshEgress is a complete no-op for
			// apps without that entitlement (including bridge-mode apps).
			if needsPeerNetwork(isolation, entitlements) {
				if meshErr := c.applyMeshEgress(entitlements, appName, appID, netnsPath,
					fmt.Sprintf("/proc/%d/ns/net", task.Pid()), ip); meshErr != nil {
					c.logger.Error("wendy net egress setup failed; failing container start",
						zap.String("app_id", appID), zap.Error(meshErr))
					return nil, failPreparedTask(fmt.Errorf("wendy net egress setup failed for app %q: %w", appID, meshErr))
				}
			}
			// A live task keeps its namespace through an agent restart. Recovery
			// needs the ADD result to verify ingress and DNS before restoring them.
			if needsGatewayDNS(isolation, entitlements) && !retainsBridge {
				if err := writeNetworkSandboxResult(appName, cniResult); err != nil {
					return nil, failPreparedTask(fmt.Errorf("persisting CNI result for %q: %w", appName, err))
				}
			}

			// All network configuration is now complete. Transfer ownership to the
			// client map and persist the namespace path into container metadata so
			// future NewTask calls join it without another CNI DEL+ADD cycle.
			c.mu.Lock()
			if c.appStopping[appID] {
				c.mu.Unlock()
				return nil, failPreparedTask(fmt.Errorf("app %q stopped during network sandbox setup; container not started", appID))
			}
			if retainsBridge && bridgeDNSHealthy && persistentNetns && identity != "" {
				if err := writeNetworkSandboxResult(appName, cniResult); err == nil {
					if err := c.persistNetworkNamespace(ctx, container, netnsPath, identity, ip); err == nil {
						c.registerNetworkSandbox(&networkSandbox{
							appID: appID, serviceName: serviceName, containerID: appName,
							identity: identity, path: netnsPath, ip: ip, result: cniResult,
							isolation: isolation, entitlements: append([]appconfig.Entitlement(nil), entitlements...), cleanup: cleanupNetns,
						})
						keepNetns = true
					} else {
						_ = os.Remove(networkSandboxResultPath(appName))
						c.logger.Warn("Could not persist reusable network namespace", zap.String("container_id", appName), zap.Error(err))
					}
				} else {
					c.logger.Warn("Could not persist reusable CNI result", zap.String("container_id", appName), zap.Error(err))
				}
			}
			c.mu.Unlock()
			networkFinalizeDuration = time.Since(phaseStarted)
		}
	}

	if hasAvahiEntitlement(entitlements) {
		avahiStartedForTask = true
		if err := c.startAvahiForTask(ctx, container.ID(), task.Pid()); err != nil {
			return nil, failPreparedTask(fmt.Errorf("starting avahi bridge for app %q: %w", appID, err))
		}
	}
	// An npu app that sees the host's /dev finds the -secure FastRPC nodes
	// there, which it may not open. Cover each with its granted node while the
	// runtime still holds the entrypoint, so the vendor library's first open
	// succeeds. Never through failPreparedTask: see fastrpc_cover.go.
	if entitlementsContain(entitlements, appconfig.EntitlementNPU) {
		c.coverSecureFastRPCNames(ctx, container, appName, task.Pid())
	}
	// Cover the camera shares while the runtime still holds the entrypoint,
	// so the app's first open of a camera path finds its share node. Never
	// through failPreparedTask: sharing never stops or delays a start (R2),
	// and a camera not covered is the real camera. A start that fails from
	// here on lets go of the namespace the cover took.
	if sharesCamera(containerLabels) {
		sharingContainer := container.ID()
		phaseStarted = time.Now()
		covered := c.coverCameraShares(ctx, sharingContainer, appName, task.Pid())
		cameraShareCoverDuration = time.Since(phaseStarted)
		if covered {
			defer func() {
				if !taskStarted {
					c.releaseCameraShares(sharingContainer)
				}
			}()
		}
	}
	// Order the release of the entrypoint against whole-app StopContainer's
	// appStopping marker. Per-container stop/delete also holds our keyed lock.
	// The IO context survives RPC disconnect, but a request canceled during
	// preparation must not release a new application process.
	c.mu.Lock()
	muHeld = true
	if c.appStopping[appID] {
		return nil, failPreparedTask(fmt.Errorf("%w: %q", errAppStopping, appID))
	}
	if err := ctx.Err(); err != nil {
		return nil, failPreparedTask(fmt.Errorf("container %q start canceled before execution: %w", appName, err))
	}
	if _, virtual := appconfig.VirtualNetwork(parseEntitlementsFromAnnotations(containerLabels)); virtual && appconfig.IsSharedNamespaceIsolation(isolation) {
		primary, pid, err := c.sharedPrimary(ctx, appID, appName)
		if err != nil {
			return nil, failPreparedTask(err)
		}
		if containerLabels[labelSharedVirtualNetwork] == "true" {
			path := fmt.Sprintf("/proc/%d/ns/net", pid)
			if primary == nil || !runtimeSpecJoinsNetworkSandbox(storedSpec, path) || !taskUsesNetworkSandbox(path, task.Pid()) {
				return nil, failPreparedTask(fmt.Errorf("service %q could not join the running primary's virtual network; restart the app group", serviceName))
			}
			primaryLabels, err := primary.Labels(ctx)
			if err != nil {
				return nil, failPreparedTask(err)
			}
			if !appconfig.CompatibleVirtualNetworks(parseEntitlementsFromAnnotations(primaryLabels), parseEntitlementsFromAnnotations(containerLabels)) {
				return nil, failPreparedTask(fmt.Errorf("shared virtual network policy changed for %q; redeploy the app group", serviceName))
			}
			c.setPrimaryPID(appID, pid)
		} else if primary != nil {
			return nil, failPreparedTask(fmt.Errorf("service %q was created before primary %q started; redeploy it to join the shared virtual network", serviceName, primary.ID()))
		}
	}

	phaseStarted = time.Now()
	if err := task.Start(ctx); err != nil {
		return nil, failPreparedTask(fmt.Errorf("starting task for %q: %w", appName, err))
	}
	runtimeStartDuration = time.Since(phaseStarted)
	taskStarted = true
	if appconfig.IsSharedNamespaceIsolation(isolation) {
		primaryPID, hasPrimary := c.getPrimaryPID(appID)
		if !hasPrimary || c.runningPrimary(ctx, appID, primaryPID) == nil {
			c.setPrimaryPID(appID, task.Pid())
		}
	}
	muHeld = false
	c.mu.Unlock()
	// The successfully started task now owns its proxies until stop/delete.
	dbusProxyStartedForTask = false
	avahiStartedForTask = false
	c.logger.Info("Container started", zap.String("app_name", appName))
	c.startPostStartAgentHook(postStartAgentCommand, appName, services.ClientAuditFields(ctx)...)

	c.logger.Info("Container start phase timings",
		zap.String("container_name", appName),
		zap.Bool("cni_bridge", needsBridge),
		zap.Bool("netns_anchored", netnsAnchored),
		zap.Duration("lock_wait", lockWait),
		zap.Duration("resolve_container", resolveDuration),
		zap.Duration("delete_stale_task", staleTaskDuration),
		zap.Duration("new_task", newTaskDuration),
		zap.Duration("register_wait", waitDuration),
		zap.Duration("runtime_start", runtimeStartDuration),
		zap.Duration("anchor_netns", netnsAnchorDuration),
		zap.Duration("cni_delete", cniDeleteDuration),
		zap.Duration("cni_add", cniAddDuration),
		zap.Duration("network_finalize", networkFinalizeDuration),
		zap.Duration("camera_share_cover", cameraShareCoverDuration),
		zap.Duration("total", time.Since(startStarted)),
	)

	// Stream output from the pipes.
	outputCh := make(chan services.ContainerOutput, 64)
	outputOwner := c.trackTaskOutput(appName, task.Pid())
	// Set before streamOutput, its only reader, starts.
	outputOwner.cameraShared = sharesCamera(containerLabels)
	outputOwner.secretMount = secretDir
	secretsStarted = true
	meshIngressStarted = true
	nanStartLease.committed = true
	go c.streamOutput(taskCtx, task, exitStatusCh, outputCh, appName, nanTaskAppID, meshIngressRun, outputOwner, stdoutR, stderrR, stdoutW, stderrW)

	// A scan while the app was stopped may have released its last ROS 2 reader.
	if containerLabels[appconfig.ROS2AnnotationKey] != "" && c.cameraLoopbackProvider != nil {
		c.cameraLoopbackProvider.RequestROS2CameraRefresh()
	}

	// Recompute camera-loopback nodes/consumers from truth now that this
	// container is running: it may have just become an entitled consumer.
	// context.WithoutCancel because ctx belongs to this RPC and must not be
	// canceled by the caller returning before the sync goroutine runs; `go`
	// because a loopback problem must never delay or fail container start
	// (see SyncCameraLoopbacks).
	go c.SyncCameraLoopbacks(context.WithoutCancel(ctx))

	return outputCh, nil
}

// StartContainerWithStdin uses the same validated task-start lifecycle as
// StartContainer and only changes the task's stdin stream.
func (c *Client) StartContainerWithStdin(ctx context.Context, appName string, stdin io.Reader, postStartAgentCommand string, restartPolicy *agentpb.RestartPolicy) (<-chan services.ContainerOutput, error) {
	return c.startContainer(ctx, appName, stdin, postStartAgentCommand, restartPolicy)
}

// roleMayDrive refuses, on a Closed device, an exec into or an attach to an
// app whose entitlements the caller's role could not deploy: exec copies the
// container's process spec, so the command runs with its privileges.
func roleMayDrive(ctx context.Context, ctr containerd.Container) error {
	if _, closed := trustedkeys.CallerRole(ctx); !closed {
		return nil
	}
	labels, err := ctr.Labels(ctx)
	if err != nil {
		return fmt.Errorf("reading the app's entitlements: %w", err)
	}
	return entitlementRoleError(ctx, &appconfig.AppConfig{Entitlements: parseEntitlementsFromAnnotations(labels)})
}

// execCounter disambiguates concurrent exec IDs within the agent process.
var execCounter atomic.Uint64

// Compile-time guarantee that *Client satisfies the optional exec capability the
// ExecContainer RPC type-asserts for (the assertion there is only runtime).
var _ services.ContainerExecer = (*Client)(nil)

// runningContainerForApp resolves a single container by its name or app label.
func (c *Client) runningContainerForApp(ctx context.Context, appName string) (containerd.Container, error) {
	container, err := c.client.LoadContainer(ctx, appName)
	if err != nil {
		ctrs, labelErr := c.containersForApp(ctx, appName)
		if labelErr != nil || len(ctrs) == 0 {
			return nil, fmt.Errorf("loading container %q: %w", appName, err)
		}
		if len(ctrs) > 1 {
			return nil, fmt.Errorf("app %q has multiple service containers; use the full container name (appID_serviceName) to exec into a specific service", appName)
		}
		container = ctrs[0]
	}
	return container, nil
}

// ExecInContainer runs command inside the named app's running container,
// docker `exec -it` style. When tty is true a PTY is allocated (stderr is
// merged into stdout) and resize events ([rows, cols]) are applied to the
// process. Returns the process exit code. Implements services.ContainerExecer.
func (c *Client) ExecInContainer(ctx context.Context, appName string, command []string, tty bool, stdin io.Reader, stdout, stderr io.Writer, resize <-chan [2]uint32) (int, error) {
	if _, _, err := ParseContainerName(appName); err != nil {
		return -1, fmt.Errorf("ExecInContainer: invalid app name: %w", err)
	}
	if len(command) == 0 {
		return -1, fmt.Errorf("ExecInContainer: empty command")
	}
	ctx = c.withNamespace(ctx)

	container, err := c.runningContainerForApp(ctx, appName)
	if err != nil {
		return -1, err
	}
	// Container handles resolve operations by ID. Keep replacement serialized
	// from the role check through exec creation, then release before waiting
	// for the interactive session to finish.
	unlock := sync.OnceFunc(c.lockNetworkOperation(container.ID()))
	defer unlock()
	if err := roleMayDrive(ctx, container); err != nil {
		return -1, err
	}
	task, err := container.Task(ctx, nil)
	if err != nil {
		return -1, fmt.Errorf("container %q not running: %w", appName, err)
	}
	spec, err := container.Spec(ctx)
	if err != nil {
		return -1, fmt.Errorf("reading container spec for %q: %w", appName, err)
	}
	pspec := appExecProcess(spec.Process)
	pspec.Terminal = tty
	pspec.Args = command

	var ioCreator cio.Creator
	if tty {
		// With a terminal, stdout/stderr are multiplexed onto the PTY master, so
		// stderr is left nil (containerd ignores it in terminal mode).
		ioCreator = cio.NewCreator(cio.WithStreams(stdin, stdout, nil), cio.WithTerminal)
	} else {
		ioCreator = cio.NewCreator(cio.WithStreams(stdin, stdout, stderr))
	}

	execID := fmt.Sprintf("exec-%d-%d", time.Now().UnixNano(), execCounter.Add(1))
	proc, err := task.Exec(ctx, execID, pspec, ioCreator)
	if err != nil {
		return -1, fmt.Errorf("exec in container %q: %w", appName, err)
	}
	unlock()
	return runExecProcess(ctx, proc, tty, resize, 5*time.Second)
}

// runExecProcess owns the exec from creation through deletion. The stream's
// cancellation ends the command, but must not cancel the RPCs that kill and
// remove it. WithoutCancel preserves the containerd namespace and tracing values.
func runExecProcess(ctx context.Context, proc containerd.Process, tty bool, resize <-chan [2]uint32, cleanupTimeout time.Duration) (int, error) {
	baseCtx := context.WithoutCancel(ctx)
	waitCtx, cancelWait := context.WithCancel(baseCtx)
	defer cancelWait()
	defer func() {
		if pio := proc.IO(); pio != nil {
			pio.Cancel()
		}
		cleanupCtx, cancel := context.WithTimeout(baseCtx, cleanupTimeout)
		defer cancel()
		_, _ = proc.Delete(cleanupCtx, containerd.WithProcessKill)
	}()

	// A Wait bound to ctx can report cancellation while the process is still
	// running. Keep observing real exit until cleanup finishes instead.
	statusC, err := proc.Wait(waitCtx)
	if err != nil {
		return -1, fmt.Errorf("waiting on exec: %w", err)
	}
	if err := proc.Start(ctx); err != nil {
		return -1, fmt.Errorf("starting exec: %w", err)
	}

	if tty && resize != nil {
		go func() {
			for {
				select {
				case <-waitCtx.Done():
					return
				case sz, ok := <-resize:
					if !ok {
						return
					}
					// Resize takes width (columns), then height (rows).
					_ = proc.Resize(ctx, sz[1], sz[0])
				}
			}
		}()
	}

	select {
	case st, ok := <-statusC:
		if !ok {
			return -1, fmt.Errorf("exec exit status stream closed without a status")
		}
		if err := st.Error(); err != nil {
			return -1, err
		}
		// Preserve all output before returning an exit code. If the client
		// disconnects during the drain, cleanup cancels the FIFO readers.
		if pio := proc.IO(); pio != nil {
			drained := make(chan struct{})
			go func() { pio.Wait(); close(drained) }()
			select {
			case <-drained:
			case <-ctx.Done():
				return -1, ctx.Err()
			}
		}
		return int(st.ExitCode()), nil
	case <-ctx.Done():
		cleanupCtx, cancel := context.WithTimeout(baseCtx, cleanupTimeout)
		defer cancel()
		_ = proc.Kill(cleanupCtx, syscall.SIGKILL)
		select {
		case <-statusC:
		case <-cleanupCtx.Done():
		}
		return -1, ctx.Err()
	}
}

var deviceHostnameWithSuffix = func() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return ""
	}
	return h + ".local"
}

// agentVersion and deviceName supply WENDY_AGENT_VERSION and
// WENDY_DEVICE_NAME. Tests replace them.
var (
	agentVersion = func() string { return version.Version }
	deviceName   = services.DeviceName
)

// fallbackContainerEnv holds generic default env entries that are injected
// only when neither the image config nor the caller defines the same key.
// Unlike the WENDY_* identity vars (which are appended last so they always
// win), these are plain fallbacks: appending them unconditionally after the
// image env would silently clobber image-set values under OCI last-one-wins
// semantics — e.g. CUDA images ship PATH=/usr/local/cuda/bin:… which a
// trailing generic PATH discarded (WDY-1825).
var fallbackContainerEnv = []string{
	"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	"TERM=xterm",
}

// appendFallbackEnv appends each fallbackContainerEnv entry to env unless env
// already defines the same key. It must be called after the image env and the
// caller-supplied env have been merged.
func appendFallbackEnv(env []string) []string {
	for _, def := range fallbackContainerEnv {
		key, _, _ := strings.Cut(def, "=")
		if !envHasKey(env, key) {
			env = append(env, def)
		}
	}
	return env
}

// mergeContainerEnv lists a container's environment in the order that decides
// which source wins, since the last assignment of a key is the one the
// process sees: the image's env, the deploy's env, the PATH and TERM fallbacks
// for keys still unset, then the Wendy identity env.
func mergeContainerEnv(imageEnv, userEnv, wendyEnv []string) []string {
	var env []string
	env = append(env, imageEnv...)
	env = append(env, userEnv...)
	env = appendFallbackEnv(env)
	return append(env, wendyEnv...)
}

// envHasKey reports whether env contains an entry that sets key (an exact
// "KEY=" prefix match).
func envHasKey(env []string, key string) bool {
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return true
		}
	}
	return false
}

// buildContainerBaseEnv builds the Wendy identity environment variables for a
// container. These are appended after the image/user env so they always win
// (last KEY wins in OCI semantics); generic defaults like PATH and TERM live
// in fallbackContainerEnv instead so they never clobber image values.
//
// Precondition: appID must pass ValidateAppID and serviceName (when non-empty)
// must pass ValidateServiceName. CreateContainerWithProgress enforces this at
// its entry point; callers that bypass it are responsible for their own check.
//
// For single-container apps (serviceName == ""):
//   - WENDY_HOSTNAME is set to the device hostname (e.g. "device.local").
//
// For multi-service apps (serviceName != ""):
//   - WENDY_HOSTNAME is set to "{serviceName}.local" so each service has a
//     distinct hostname identity.
//   - WENDY_APP_GROUP is set to appID so the service can discover its siblings.
//
// For both, WENDY_DEVICE_NAME is the device's name and WENDY_AGENT_VERSION is
// this agent's version. Like the rest of this env they are written into the
// container's stored spec when it is created, and a start reuses that spec, so
// they hold the values of the last deploy until the app is deployed again.
func buildContainerBaseEnv(appID, serviceName string) ([]string, error) {
	// Defence-in-depth: reject non-empty inputs that fail validation at the
	// injection site so callers can't accidentally inject control characters
	// into OCI env vars (SOC2-CC6, ISO27001-A.8, NIST-SI-10). Empty values are
	// allowed; they simply skip the corresponding env var (see guards below).
	if appID != "" {
		if err := appconfig.ValidateAppID(appID); err != nil {
			return nil, fmt.Errorf("buildContainerBaseEnv: invalid appID: %w", err)
		}
		// Explicit fast-fail: ValidateAppID's regex rejects these, but guard
		// explicitly at the concatenation site as well.
		if strings.ContainsAny(appID, "\x00\n\r=\t") {
			return nil, fmt.Errorf("buildContainerBaseEnv: appID contains forbidden characters")
		}
	}
	if serviceName != "" {
		if err := appconfig.ValidateServiceName(serviceName); err != nil {
			return nil, fmt.Errorf("buildContainerBaseEnv: invalid serviceName: %w", err)
		}
		if strings.ContainsAny(serviceName, "\x00\n\r=\t") {
			return nil, fmt.Errorf("buildContainerBaseEnv: serviceName contains forbidden characters")
		}
	}

	var env []string
	deviceHost := deviceHostnameWithSuffix()
	if serviceName != "" {
		// Multi-service: hostname is the service name, not the device hostname.
		env = append(env, "WENDY_HOSTNAME="+serviceName+".local")
		env = append(env, "WENDY_APP_GROUP="+appID)
	} else {
		if deviceHost != "" {
			env = append(env, "WENDY_HOSTNAME="+deviceHost)
		}
	}
	// WENDY_DEVICE_HOSTNAME is the mDNS hostname of the host device, available
	// in both single- and multi-service containers so workloads can always reach
	// the device regardless of what WENDY_HOSTNAME is set to.
	if deviceHost != "" {
		env = append(env, "WENDY_DEVICE_HOSTNAME="+deviceHost)
	}
	// WENDY_DEVICE_NAME and WENDY_AGENT_VERSION are two facts about the host
	// that an app could otherwise read only over the agent socket, which takes
	// the admin entitlement. They come from the host and not from the deploy,
	// so a value that is unknown or cannot be written safely is left out and
	// the create goes ahead.
	if name := deviceName(); usableHostEnvValue(name) {
		env = append(env, "WENDY_DEVICE_NAME="+name)
	}
	// WENDY_APP_ID is injected unconditionally (all network modes) so app code
	// can always read its own identity. The OTel identity vars are injected only
	// under host networking (in injectOTELEnvIfNeeded) because the OTLP receiver
	// is only reachable in that mode.
	if appID != "" {
		env = append(env, "WENDY_APP_ID="+appID)
	}
	if v := agentVersion(); usableHostEnvValue(v) {
		env = append(env, "WENDY_AGENT_VERSION="+v)
	}
	return env, nil
}

// usableHostEnvValue reports whether a value read from the host can go into a
// WENDY_* variable: it is known, and it holds none of the characters
// buildContainerBaseEnv refuses in an app ID or a service name.
func usableHostEnvValue(value string) bool {
	return value != "" && !strings.ContainsAny(value, "\x00\n\r=\t")
}

// validateUserEnv rejects caller-supplied env entries that contain characters
// which could break the OCI env format or enable injection attacks.
// Mirrors the defence-in-depth checks in buildContainerBaseEnv (SOC2-CC6, NIST-SI-10).

// validateUserEnv checks caller-supplied env entries (SOC2-CC6,
// NIST-SI-10): the shared rules, also applied to a deployment's configuration.
func validateUserEnv(entries []string) error {
	return appconfig.ValidateEnvEntries(entries)
}

// cycloneDDSInlineConfig is the CycloneDDS configuration passed inline via
// CYCLONEDDS_URI (not a file mount). SharedMemory (iceoryx zero-copy) is
// DISABLED: it requires an iox-roudi daemon that WendyOS does not run, and
// enabling it makes CycloneDDS block at startup ("RouDi not found - waiting")
// until the container is SIGKILLed, restart-looping. With it off, CycloneDDS
// uses UDP. Scopes app and device use it; ROS_LOCALHOST_ONLY selects loopback.
// Scopes peripherals and network use cycloneDDSBeyondDeviceConfig instead.
// Re-enabling zero-copy needs an iox-roudi system service on the device first
// (WDY-884).
const cycloneDDSInlineConfig = `<CycloneDDS><Domain><SharedMemory><Enable>false</Enable></SharedMemory></Domain></CycloneDDS>`

// cycloneDDSBeyondDeviceConfig is the CycloneDDS configuration for scopes that
// discover beyond the device (peripherals, network). It also joins the
// device's loopback, so such an app still reaches the device's own apps.
// Device-scoped apps (ROS_LOCALHOST_ONLY=1) run CycloneDDS on loopback with
// multicast off and find each other by unicast to the localhost ports of each
// participant index. A wider participant only meets them with loopback in its
// interfaces, a participant index of its own and localhost as a peer. Loopback
// is marked multicast-capable: otherwise CycloneDDS turns multicast off on
// every interface and no longer discovers anything beyond the device.
//
// interfaces limits discovery to the given peripheral interfaces; with none,
// autodetermine retains CycloneDDS selection when an external IPv4 interface
// exists. It must be false on loopback-only hosts: selecting lo explicitly and
// again through autodetermine makes CycloneDDS refuse to create the domain.
// The names come from rtps.PeripheralInterfaces, which only returns kernel
// interface names, so they are safe to place in the XML.
func cycloneDDSBeyondDeviceConfig(interfaces []string, autodetermine bool) string {
	var b strings.Builder
	b.WriteString(`<CycloneDDS><Domain><General><Interfaces><NetworkInterface name="lo" multicast="true"/>`)
	for _, name := range interfaces {
		b.WriteString(`<NetworkInterface name="` + name + `"/>`)
	}
	if autodetermine {
		b.WriteString(`<NetworkInterface autodetermine="true"/>`)
	}
	b.WriteString(`</Interfaces></General>`)
	b.WriteString(`<Discovery><ParticipantIndex>auto</ParticipantIndex><Peers><Peer address="127.0.0.1"/></Peers></Discovery>`)
	b.WriteString(`<SharedMemory><Enable>false</Enable></SharedMemory></Domain></CycloneDDS>`)
	return b.String()
}

// ros2PeripheralInterfaces finds the device's peripheral interfaces; tests
// replace it.
var ros2PeripheralInterfaces = func() ([]string, error) {
	return rtps.PeripheralInterfaces()
}

// buildROS2Env returns ROS2 environment variables for the container resolved
// from the app's frameworks.ros2 config (group-level, overridden by the
// service-level config for multi-service apps). The injected set is
// ROS_DOMAIN_ID, RMW_IMPLEMENTATION, CYCLONEDDS_URI (CycloneDDS only), and both
// discovery-scope variables (WDY-884).
//
// Returns an error rather than nil for an invalid config. It used to return nil,
// which meant the container started with *no* ROS 2 environment at all — so
// ROS_DOMAIN_ID fell back to 0, the global default domain everything else is on.
// A validation gap upstream therefore produced maximum exposure instead of a
// failure, which is the wrong direction for a mechanism whose job is isolation.
func buildROS2Env(appCfg *appconfig.AppConfig, appID, serviceName string) ([]string, error) {
	ros2 := appCfg.ResolveROS2ConfigForService(serviceName)
	if ros2 == nil {
		return nil, nil
	}
	domainID := ros2.ResolvedDomainID(appID)
	if domainID < 0 {
		return nil, fmt.Errorf("frameworks.ros2.domainId is outside [%d,%d]; refusing to start "+
			"the container without ROS_DOMAIN_ID isolation (it would default to domain 0)",
			appconfig.ROS2DomainIDMin, appconfig.ROS2DomainIDMax)
	}
	scope := ros2.ResolvedScope()
	if scope == "" {
		return nil, fmt.Errorf("frameworks.ros2 scope %q / discoveryScope %q is not valid; refusing to "+
			"start the container with an undefined DDS discovery scope", ros2.Scope, ros2.DiscoveryScope)
	}
	// Peripherals without any peripheral interface is exactly device scope.
	var peripherals []string
	if scope == appconfig.ROS2ScopePeripherals {
		var err error
		if peripherals, err = ros2PeripheralInterfaces(); err != nil {
			return nil, fmt.Errorf("finding peripheral interfaces for frameworks.ros2 scope %q: %w", scope, err)
		}
		if len(peripherals) == 0 {
			scope = appconfig.ROS2ScopeDevice
		}
	}
	env := []string{fmt.Sprintf("ROS_DOMAIN_ID=%d", domainID)}
	// ResolvedRMW validates against a fixed allowlist and returns "" for
	// unknown values, so arbitrary wendy.json strings can never reach the
	// container environment (SOC2-CC6, ISO27001-A.8, NIST-SI-10).
	if rmw := ros2.ResolvedRMW(); rmw != "" {
		env = append(env, "RMW_IMPLEMENTATION="+rmw)
		if rmw == appconfig.ROS2DefaultRMW {
			if scope == appconfig.ROS2ScopePeripherals || scope == appconfig.ROS2ScopeNetwork {
				autodetermine := false
				if scope == appconfig.ROS2ScopeNetwork {
					var err error
					autodetermine, err = ros2HasExternalIPv4()
					if err != nil {
						return nil, fmt.Errorf("finding network interfaces for frameworks.ros2: %w", err)
					}
				}
				env = append(env, "CYCLONEDDS_URI="+cycloneDDSBeyondDeviceConfig(peripherals, autodetermine))
			} else {
				env = append(env, "CYCLONEDDS_URI="+cycloneDDSInlineConfig)
			}
		}
	}
	// Scopes app and device discover over loopback only; app is kept to itself
	// by its own domain (ResolvedDomainID). Peripherals discovers beyond the
	// device, but CycloneDDS is limited to loopback and the peripheral
	// interfaces above. Network discovers on loopback and the device's network.
	//
	// Both variables are set, not just ROS_LOCALHOST_ONLY. That one has been
	// deprecated since Iron in favour of ROS_AUTOMATIC_DISCOVERY_RANGE, and
	// ROS2Config.Distro explicitly advertises "jazzy" — so on the newer distros we
	// claim to support, the sole mechanism enforcing app-local isolation was at
	// best deprecated. For an app carrying `network: host` it is the only thing
	// between that app and every other DDS participant on the device.
	if scope == appconfig.ROS2ScopeNetwork || scope == appconfig.ROS2ScopePeripherals {
		env = append(env, "ROS_LOCALHOST_ONLY=0", "ROS_AUTOMATIC_DISCOVERY_RANGE=SUBNET")
	} else {
		env = append(env, "ROS_LOCALHOST_ONLY=1", "ROS_AUTOMATIC_DISCOVERY_RANGE=LOCALHOST")
	}
	return env, nil
}

// injectOTELEnvIfNeeded appends OTEL exporter env vars to env when host
// networking is in effect and the endpoint is not already configured. Besides
// the endpoint and protocol, it sets OTEL_SERVICE_NAME to the single-container
// app ID or multi-service container name, and OTEL_RESOURCE_ATTRIBUTES
// (wendy.app.name) to the owning app ID. This keeps services distinguishable
// while allowing `wendy device logs --app <id>` to select the whole app. It
// must be called after the image env has been merged so that image-set values
// take precedence.
//
// appID is passed explicitly (rather than read from appCfg.AppID) so the
// caller's AppConfig struct is never mutated, which would affect concurrent or
// retry uses of the same pointer.
func injectOTELEnvIfNeeded(env []string, appCfg *appconfig.AppConfig, appID string) []string {
	if !hasHostNetworkEntitlement(appCfg) {
		return env
	}
	hasEndpoint, hasProtocol := false, false
	hasServiceName, hasResourceAttrs := false, false
	for _, e := range env {
		switch {
		case strings.HasPrefix(e, "OTEL_EXPORTER_OTLP_ENDPOINT="):
			hasEndpoint = true
		case strings.HasPrefix(e, "OTEL_EXPORTER_OTLP_PROTOCOL="):
			hasProtocol = true
		case strings.HasPrefix(e, "OTEL_SERVICE_NAME="):
			hasServiceName = true
		case strings.HasPrefix(e, "OTEL_RESOURCE_ATTRIBUTES="):
			hasResourceAttrs = true
		}
	}
	// Endpoint/protocol: only point the exporter at our receiver when the image
	// hasn't already configured one.
	if !hasEndpoint {
		otelPort := os.Getenv("WENDY_OTEL_PORT")
		if otelPort == "" {
			otelPort = "4317"
		}
		if p, err := strconv.Atoi(otelPort); err != nil || p < 1 || p > 65535 {
			otelPort = "4317"
		}
		env = append(env, "OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:"+otelPort)
		if !hasProtocol {
			env = append(env, "OTEL_EXPORTER_OTLP_PROTOCOL=grpc")
		}
	}
	// Identity: set regardless of where the exporter points, so `wendy device
	// logs --app <id>` can match even when the image preset its own endpoint.
	// Image-set values still take precedence.
	if appID != "" {
		if !hasServiceName {
			serviceName := appID
			if appCfg.ServiceName != "" {
				serviceName = ContainerName(appID, appCfg.ServiceName)
			}
			env = append(env, "OTEL_SERVICE_NAME="+serviceName)
		}
		if !hasResourceAttrs {
			env = append(env, "OTEL_RESOURCE_ATTRIBUTES=wendy.app.name="+appID)
		}
	}
	return env
}

func hasHostNetworkEntitlement(appCfg *appconfig.AppConfig) bool {
	return entitlementsUseHostNetwork(appCfg.Entitlements)
}

// boardDetect identifies the host SBC. Behind a var so tests can simulate a
// Jetson or a non-Jetson host without touching the filesystem, mirroring the
// oci package's hook of the same name.
var boardDetect = board.Detect

// applyQualcommNPURuntime bind-mounts the host's Qualcomm AI runtime into an
// npu-entitled container; a board with no DSP is left untouched.
func (c *Client) applyQualcommNPURuntime(spec *localoci.Spec, logApplied bool) int {
	result := applyQualcommRuntime(spec)
	if !result.HasDSP {
		// No grantable FastRPC node, so the entitlement is inert on this board.
		return 0
	}
	if !result.TransportApplied && !qualcommStageExists() {
		// The DSP came up after the agent staged its runtime, or a reboot
		// emptied /run under a stored bind.
		qualcommStageMu.Lock()
		stageQualcommRuntime(c.logger)
		qualcommStageMu.Unlock()
		retry := applyQualcommRuntime(spec)
		result.Mounts += retry.Mounts
		result.TransportApplied = retry.TransportApplied
	}
	if !result.TransportApplied {
		c.logger.Warn("npu entitlement granted but Qualcomm FastRPC transport was not applied",
			zap.Int("mounts", result.Mounts))
		return result.Mounts
	}
	if logApplied && result.Mounts > 0 {
		c.logger.Info("Applied Qualcomm NPU runtime", zap.Int("mounts", result.Mounts))
	}
	return result.Mounts
}

// The Qualcomm runtime calls are behind vars so tests need no DSP. Staging
// rewrites one directory, so creates and starts take turns.
var (
	applyQualcommRuntime = cdi.ApplyQualcommNPURuntime
	stageQualcommRuntime = cdi.EnsureQualcommNPURuntime
	qualcommStageExists  = cdi.QualcommNPURuntimeStageExists
	qualcommStageMu      sync.Mutex
)

// hostHasNVIDIAGPU is behind a var so tests need not run on a given GPU.
var hostHasNVIDIAGPU = localoci.HostHasNVIDIAGPU

// needsNvidiaCDI reports whether CreateContainer should apply the host's
// NVIDIA CDI spec (library mounts, extra device nodes, driver env vars) to
// this app's OCI spec. Both the explicit gpu entitlement AND — on a Jetson —
// the display entitlement trigger it: applyDisplay's own doc comment promises
// that "the NVIDIA EGL/GLES userspace is injected from the host via CDI" for a
// Jetson app, but before this fix that injection only happened for apps that
// also declared gpu — an app requesting display alone (no gpu) got /dev/dri and
// the NVIDIA_DRIVER_CAPABILITIES=all env var from applyDisplay but none of
// the actual library/device mounts CDI provides, so its EGL/GLES calls had
// nothing real to bind to. Merging CDI's container edits is not a new grant
// of trust for a display app: applyDisplay already sets
// NVIDIA_VISIBLE_DEVICES=all and NVIDIA_DRIVER_CAPABILITIES=all on Jetson
// once display is requested, so this only fulfills what that entitlement
// already declares.
func needsNvidiaCDI(appCfg *appconfig.AppConfig) bool {
	// An explicit GPU entitlement attempts NVIDIA CDI/CSV provisioning wherever
	// the GPU may be NVIDIA's — including the warnings applyNvidiaCDI logs when
	// the host has no GPU at all, which are the point of asking for a GPU that
	// isn't there. A host whose GPU is another vendor's is served by that grant.
	if appCfg.HasEntitlement(appconfig.EntitlementGPU) {
		return hostHasNVIDIAGPU()
	}
	// A display entitlement only implies NVIDIA userspace on a Jetson. Gating on
	// the same board check applyDisplay uses for NVIDIA_DRIVER_CAPABILITIES keeps
	// the two in step, and keeps a Raspberry Pi display app — which has no NVIDIA
	// anything — out of applyNvidiaCDI's "no CDI spec found" warning path.
	return appCfg.HasEntitlement(appconfig.EntitlementDisplay) && boardDetect().IsJetson()
}

// needsQualcommNPURuntime reports whether the container should receive the host's
// Qualcomm AI runtime. The npu entitlement grants the FastRPC transport and the
// dma-buf heap but no userspace to drive them, so without this an entitled app holds
// a DSP it cannot reach.
func needsQualcommNPURuntime(appCfg *appconfig.AppConfig) bool {
	return appCfg.HasEntitlement(appconfig.EntitlementNPU)
}

// entitlementsUseHostNetwork reports whether the entitlements put the container
// on the HOST network namespace — a network entitlement with mode host,
// host-admin, or omitted (empty), matching applyNetwork's host-netns selection.
// Such a container's non-loopback listening ports are reachable on the device's
// real interfaces.
func entitlementsUseHostNetwork(ents []appconfig.Entitlement) bool {
	for _, e := range ents {
		if e.Type == appconfig.EntitlementNetwork && (e.Mode == "host" || e.Mode == "host-admin" || e.Mode == "") {
			return true
		}
	}
	return false
}

func expandAgentHook(command, appName string) string {
	return os.Expand(command, func(key string) string {
		switch key {
		case "WENDY_HOSTNAME":
			return "localhost"
		case "WENDY_APP_ID":
			return appName
		default:
			return os.Getenv(key)
		}
	})
}

var startPostStartHookCommand = func(argv []string) (func() error, error) {
	// SECURITY (WDY-1009): exec the hook directly via argv. The command must
	// never be passed to a shell — doing so would let any app's wendy.json
	// inject arbitrary commands that run as the agent (root) on the host,
	// bypassing the container sandbox and entitlement boundary.
	if len(argv) == 0 {
		// Keep the argv[0] invariant local to the runner so a future caller
		// gets an error rather than a panic.
		return nil, errors.New("postStart hook argv is empty")
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	oomscore.ResetChild(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd.Wait, nil
}

// caller identifies who asked for the start, for the audit record.
func (c *Client) startPostStartAgentHook(command, appName string, caller ...zap.Field) bool {
	if command == "" {
		return false
	}

	// Expand ${WENDY_*}/env references, then split into argv on whitespace.
	// Because the result is exec'd directly (no shell), shell metacharacters in
	// the command or in any expanded value are inert — they become literal
	// arguments rather than new commands.
	argv := strings.Fields(expandAgentHook(command, appName))
	if len(argv) == 0 {
		// Log the raw (pre-expansion) command, not the expanded value: it is the
		// developer-authored wendy.json string (variable references, not their
		// expanded values), so it is safe to log and tells the operator which
		// hook misfired.
		c.logger.Warn("postStart agent hook expanded to an empty command; skipping",
			zap.String("app_name", appName),
			zap.String("configured_command", command),
		)
		return false
	}
	// strings.Fields does not honor shell quoting, so a quoted argument is split
	// on whitespace. Warn rather than mis-execute silently; quoting users should
	// move the logic into a script file.
	if strings.ContainsAny(command, `"'`) {
		c.logger.Warn("postStart agent hook contains quote characters; quoting is not honored and arguments are split on whitespace — move shell logic into a script file",
			zap.String("app_name", appName),
			zap.String("configured_command", command),
		)
	}
	// Audit (WDY-4398): this runs as root on the host, so record it like a
	// host shell session. The command is logged as sent, before expansion:
	// expanded agent environment values may hold secrets.
	audit := append([]zap.Field{zap.String("app_name", appName), zap.String("command", command)}, caller...)
	wait, err := startPostStartHookCommand(argv)
	if err != nil {
		c.logger.Warn("post-start host command not started", append(audit, zap.Error(err))...)
		return false
	}
	c.logger.Info("post-start host command started", audit...)
	go func() {
		err := wait()
		code := 0
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else if err != nil {
			code = -1
		}
		c.logger.Info("post-start host command exited", append(audit, zap.Int("exit_code", code), zap.Error(err))...)
	}()
	return true
}

// A stale STOPPED task may leave a live shim whose Kill/Delete RPC never
// completes. The exit wait alone is not enough; bound the whole lookup and
// teardown so a manual start returns and an automatic restart can retry.
const staleTaskCleanupTimeout = 30 * time.Second

func (c *Client) deleteStaleTask(ctx context.Context, container containerd.Container, appName string) error {
	return c.deleteStaleTaskWithTimeout(ctx, container, appName, staleTaskCleanupTimeout)
}

func (c *Client) deleteStaleTaskWithTimeout(ctx context.Context, container containerd.Container, appName string, timeout time.Duration) error {
	cleanupCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	existingTask, taskErr := container.Task(cleanupCtx, nil)
	if errdefs.IsNotFound(taskErr) {
		return nil // No task to clean up.
	}
	if taskErr != nil {
		if cleanupCtx.Err() != nil {
			return fmt.Errorf("loading stale task: %w", cleanupCtx.Err())
		}
		if errors.Is(taskErr, context.Canceled) || errors.Is(taskErr, context.DeadlineExceeded) {
			return fmt.Errorf("loading stale task: %w", taskErr)
		}
		// An orphan can exist in the runtime while container.Task cannot load
		// it. Preserve the NewTask/AlreadyExists repair path for that case.
		c.logger.Warn("Could not load stale task; NewTask will check for an orphan",
			zap.String("app_name", appName), zap.Error(taskErr))
		return nil
	}
	if err := c.terminateTask(cleanupCtx, existingTask, appName, syscall.SIGKILL, killWaitTimeout, killWaitTimeout); err != nil {
		return fmt.Errorf("deleting stale task: %w", err)
	}
	return nil
}

// isMissingRuncStateDir reports whether err is runc's own "cannot open
// directory" failure for a task's state directory under
// /run/containerd/runc/<namespace>/<containerID>. Observed live: a half-dead
// task whose state dir had been removed out from under it wedged both
// StopContainer and `ctr tasks rm -f` indefinitely — runc's delete path
// stats the directory before it will proceed, so an absent (even empty) dir
// is a permanent failure until the directory exists again. Returns the
// missing directory path so the caller can recreate it and retry.
//
// The literal string this matches was captured from the error observed on
// hardware:
//
//	cannot open directory `/run/containerd/runc/default/com.wendylabs.examples.mcp-example`: No such file or directory
func isMissingRuncStateDir(err error) (dir string, ok bool) {
	if err == nil {
		return "", false
	}
	msg := err.Error()
	const marker = "cannot open directory `"
	idx := strings.Index(msg, marker)
	if idx < 0 {
		return "", false
	}
	rest := msg[idx+len(marker):]
	end := strings.IndexByte(rest, '`')
	if end < 0 {
		return "", false
	}
	dir = rest[:end]
	if !strings.HasPrefix(dir, "/run/containerd/runc/") {
		return "", false
	}
	return dir, true
}

// recoverMissingRuncStateDir classifies err via isMissingRuncStateDir and, if
// it matches, delegates the actual recovery (mkdir + retry) to
// recreateRuncStateDirAndRetry. Any other error — including nil — passes
// through unchanged and retry is never called.
//
// Shared by forceDeleteTask (replace path) and terminateTask (stop path,
// task_teardown.go): both ultimately delete a containerd task and both can
// hit the exact same live-observed wedge, so both need the same recovery
// rather than only the replace path having it (the stop path was the one
// actually observed wedged on hardware).
func (c *Client) recoverMissingRuncStateDir(containerID string, err error, retry func() error) error {
	dir, ok := isMissingRuncStateDir(err)
	if !ok {
		return err
	}
	return c.recreateRuncStateDirAndRetry(containerID, dir, err, retry)
}

// runcStateDirMkdirAll is a seam over os.MkdirAll: recreateRuncStateDirAndRetry
// calls through it rather than os.MkdirAll directly so tests can verify the
// full forceDeleteTask/terminateTask recovery wiring — including
// isMissingRuncStateDir's hardcoded /run/containerd/runc/ prefix check —
// without needing real root-owned /run filesystem access on the test host.
// Production code never reassigns it.
var runcStateDirMkdirAll = os.MkdirAll

// recreateRuncStateDirAndRetry recreates dir (the runc task state directory
// isMissingRuncStateDir extracted from origErr) and, if that succeeds, calls
// retry and returns its result. If MkdirAll fails, origErr is returned
// unchanged and retry is never called. Split out from
// recoverMissingRuncStateDir so it can be unit-tested directly against an
// arbitrary writable directory, independent of isMissingRuncStateDir's
// /run/containerd/runc/ prefix requirement (which a test can't satisfy
// without root on a real Linux host).
func (c *Client) recreateRuncStateDirAndRetry(containerID, dir string, origErr error, retry func() error) error {
	// Mode 0o711 matches runc's own permissions for per-container state
	// dirs: traversable by root, opaque to other users.
	if mkErr := runcStateDirMkdirAll(dir, 0o711); mkErr != nil {
		c.logger.Warn("Failed to recreate missing runc state dir",
			zap.String("container_id", containerID),
			zap.String("dir", dir),
			zap.Error(mkErr),
		)
		return origErr
	}
	c.logger.Info("Recreated missing runc state dir, retrying delete",
		zap.String("container_id", containerID),
		zap.String("dir", dir),
	)
	return retry()
}

// forceDeleteTask uses the low-level containerd task service to delete a task
// by container ID. This handles orphaned tasks where container.Task() fails
// because the shim process is gone but task metadata remains in the runtime.
//
// If the delete fails because runc's state directory for the task is missing
// (recoverMissingRuncStateDir), it recreates the empty directory runc expects
// and retries once — otherwise the caller (and any subsequent
// `ctr tasks rm -f`) would fail this exact way forever, since nothing else
// ever recreates it.
func (c *Client) forceDeleteTask(ctx context.Context, containerID string) {
	_, err := c.client.TaskService().Delete(ctx, &tasks.DeleteTaskRequest{
		ContainerID: containerID,
	})
	err = c.recoverMissingRuncStateDir(containerID, err, func() error {
		_, retryErr := c.client.TaskService().Delete(ctx, &tasks.DeleteTaskRequest{
			ContainerID: containerID,
		})
		return retryErr
	})
	if err != nil {
		c.logger.Debug("Force task delete attempt",
			zap.String("container_id", containerID),
			zap.Error(err),
		)
	} else {
		c.logger.Info("Force-deleted orphaned task",
			zap.String("container_id", containerID),
		)
	}
}

// recreateContainer deletes a container (which cascades to any orphaned task)
// and recreates it with the same image, spec, and labels. This clears orphaned
// task metadata that blocks NewTask.
func (c *Client) recreateContainer(ctx context.Context, ctr containerd.Container, appName string) error {
	info, err := ctr.Info(ctx)
	if err != nil {
		return fmt.Errorf("getting container info: %w", err)
	}

	image, err := ctr.Image(ctx)
	if err != nil {
		return fmt.Errorf("getting container image: %w", err)
	}

	spec, err := ctr.Spec(ctx)
	if err != nil {
		return fmt.Errorf("getting container spec: %w", err)
	}

	specJSON, err := json.Marshal(spec)
	if err != nil {
		return fmt.Errorf("marshaling spec: %w", err)
	}

	// Derive appID and serviceName from labels — they are the authoritative
	// source (set at creation time by wendyLabels). Parsing the container name
	// is intentionally avoided: the name format is an encoded composite of
	// appID+serviceName and labels are unambiguous (SOC2-CC8).
	labelAppID := info.Labels[labelKeyAppID]
	labelSvcName := info.Labels[labelKeyServiceName]
	if labelAppID == "" {
		// Fallback for containers created before label-based identity was
		// introduced; parse the name as a best-effort recovery.
		var parseErr error
		labelAppID, labelSvcName, parseErr = ParseContainerName(appName)
		if parseErr != nil {
			return fmt.Errorf("refusing to recreate container with malformed name: %w", parseErr)
		}
	}
	if err := appconfig.ValidateAppID(labelAppID); err != nil {
		return fmt.Errorf("refusing to recreate container with invalid appID in labels: %w", err)
	}
	if labelSvcName != "" {
		if err := appconfig.ValidateServiceName(labelSvcName); err != nil {
			return fmt.Errorf("refusing to recreate container with invalid serviceName in labels: %w", err)
		}
	}

	// Delete the container (cascades to orphaned task).
	if err := ctr.Delete(ctx, containerd.WithSnapshotCleanup); err != nil {
		return fmt.Errorf("deleting container: %w", err)
	}
	snapshotKey := SnapshotKey(labelAppID, labelSvcName)
	_, err = c.client.NewContainer(ctx, ContainerName(labelAppID, labelSvcName),
		containerd.WithImage(image),
		containerd.WithSnapshotter(c.snapshotter),
		containerd.WithNewSnapshot(snapshotKey, image),
		containerd.WithContainerLabels(info.Labels),
		copyContainerExtensions(info.Extensions),
		containerd.WithNewSpec(
			oci.WithSpecFromBytes(specJSON),
		),
	)
	if err != nil {
		// The container is gone for good. Recreated, it keeps its ID and
		// labels, and so its camera shares.
		if sharesCamera(info.Labels) {
			c.removeCameraShares(ctr.ID())
		}
		return fmt.Errorf("recreating container: %w", err)
	}

	c.logger.Info("Recreated container to clear orphaned task", zap.String("app_name", appName))
	return nil
}

// Compile-time assertion that *Client provides the group-restart capability the
// container monitor type-asserts for. Without this, a signature drift would make
// the monitor's runtime type assertion silently fail and fall back to
// single-container restarts, leaving shared-namespace groups broken on restart.
var _ services.GroupRestarter = (*Client)(nil)

// GroupRestartAppID reports whether appName is a member of a shared-namespace
// app group (shared-ipc/shared-network with more than one service) and, if so,
// returns the bare appID. The container monitor uses this to route a member's
// restart through RestartGroup instead of an independent StartContainer, which
// would leave a secondary attached to the primary's now-dead namespace.
func (c *Client) GroupRestartAppID(ctx context.Context, appName string) (string, bool) {
	// Underscores are valid in app IDs, so a container name alone cannot
	// distinguish a service from a single-container app. Use its persisted
	// ownership and require those labels to reconstruct this exact name.
	ctx = c.withNamespace(ctx)
	ctr, err := c.client.LoadContainer(ctx, appName)
	if err != nil {
		return "", false
	}
	labels, err := ctr.Labels(ctx)
	if err != nil {
		return "", false
	}
	appID, svcName, err := containerOwnerFromLabels(appName, labels)
	if err != nil || svcName == "" {
		return "", false
	}
	if _, virtual := appconfig.VirtualNetwork(parseEntitlementsFromAnnotations(labels)); !virtual {
		c.mu.Lock()
		defer c.mu.Unlock()
		if appconfig.IsSharedNamespaceIsolation(c.getIsolation(appID)) && len(c.appServices[appID]) > 1 {
			return appID, true
		}
		return "", false
	}
	if !appconfig.IsSharedNamespaceIsolation(labels[labelKeyIsolation]) {
		return "", false
	}
	members, err := c.containersForApp(ctx, appID)
	if err != nil {
		// Retry at group granularity if the membership lookup failed.
		return appID, true
	}
	if len(members) > 1 {
		return appID, true
	}
	return "", false
}

// RestartGroup restarts every service of a shared-namespace app group as a unit.
// A secondary's namespace join is resolved at container-create time against the
// primary's *running* task, and the resolved /proc/<pid>/ns/* path is baked into
// the stored OCI spec. When the primary restarts it gets a new PID and brand-new
// kernel namespaces, so any secondary still pointing at the old PID is stranded
// in a dead (or worse, recycled) namespace — observable as a secondary that
// shares /dev/shm (a host bind-mount, PID-independent) but cannot reach the
// primary over localhost (network namespace gone).
//
// To restore the invariant it: (1) stops every member task, (2) clears the
// stale primary PID, (3) starts the primary so it re-registers a live PID, then
// (4) re-resolves each secondary's namespace join against that new PID before
// starting it. It returns the per-service output channels keyed by full
// container name so the caller can drain them.
func (c *Client) RestartGroup(ctx context.Context, appID string) (map[string]<-chan services.ContainerOutput, error) {
	ctx = c.withNamespace(ctx)

	members, err := c.containersForApp(ctx, appID)
	if err != nil {
		return nil, err
	}
	labels := make([]map[string]string, 0, len(members))
	for _, ctr := range members {
		member, err := ctr.Labels(ctx)
		if err != nil {
			return nil, err
		}
		labels = append(labels, member)
	}
	order, isolation, err := groupRestartOrder(appID, labels)
	if err != nil {
		return nil, err
	}
	if err := c.ensureGroupRestartAllowed(ctx, appID, order...); err != nil {
		return nil, err
	}

	// 1. Stop every member task so no secondary is left attached to a namespace
	//    about to be recreated. Containers are kept; only tasks are deleted.
	for _, svc := range order {
		name := ContainerName(appID, svc)
		if serr := c.stopOne(ctx, name); serr != nil {
			c.logger.Warn("RestartGroup: failed to stop group member (continuing)",
				zap.String(logfields.AppID, appID), zap.String(logfields.ServiceName, svc), zap.Error(serr))
		}
	}

	// 2. Clear the stale primary PID; the primary started below re-registers it.
	c.mu.Lock()
	c.clearPrimaryPID(appID)
	c.mu.Unlock()

	results := make(map[string]<-chan services.ContainerOutput, len(order))

	// 3. Start the primary first so setPrimaryPID records the new live PID
	//    before any secondary resolves its join against it.
	primaryName := ContainerName(appID, order[0])
	if err := c.ensureGroupRestartAllowed(ctx, appID, order[0]); err != nil {
		return nil, err
	}
	primaryCh, err := c.StartContainer(ctx, primaryName, "", nil)
	if err != nil {
		return nil, fmt.Errorf("RestartGroup: starting primary %q: %w", primaryName, err)
	}
	results[primaryName] = primaryCh

	c.mu.Lock()
	primaryPID, hasPrimary := c.getPrimaryPID(appID)
	c.mu.Unlock()
	if !hasPrimary || primaryPID == 0 {
		return results, fmt.Errorf("RestartGroup: primary %q started but no PID recorded", primaryName)
	}

	// 4. Re-resolve each secondary's namespace join against the new primary PID,
	//    then start it.
	for _, svc := range order[1:] {
		name := ContainerName(appID, svc)
		if err := c.ensureGroupRestartAllowed(ctx, appID, svc); err != nil {
			return results, err
		}
		if rerr := c.refreshSecondaryNamespaces(ctx, name, primaryPID, isolation); rerr != nil {
			c.logger.Error("RestartGroup: failed to refresh secondary namespaces",
				zap.String(logfields.AppID, appID), zap.String(logfields.ServiceName, svc), zap.Error(rerr))
			continue
		}
		ch, serr := c.StartContainer(ctx, name, "", nil)
		if serr != nil {
			if errors.Is(serr, errAppStopping) {
				return results, serr
			}
			c.logger.Error("RestartGroup: failed to start secondary",
				zap.String(logfields.AppID, appID), zap.String(logfields.ServiceName, svc), zap.Error(serr))
			continue
		}
		results[name] = ch
	}
	return results, nil
}

// Reconstruct the current topology after a group stop or an agent restart.
// Incrementally deployed services may not be in the original manifest.
func groupRestartOrder(appID string, labels []map[string]string) ([]string, string, error) {
	isolations, services := rebuildCachesFromLabels(labels)
	isolation := isolations[appID]
	if !appconfig.IsSharedNamespaceIsolation(isolation) || len(services[appID]) < 2 {
		return nil, "", fmt.Errorf("app %q is not a shared namespace group", appID)
	}
	order, err := appconfig.ServiceTopoOrder(services[appID])
	if err != nil {
		return nil, "", fmt.Errorf("resolving service order for %q: %w", appID, err)
	}
	var owner string
	var hasSecondary bool
	for _, member := range labels {
		if member[labelKeyAppID] != appID || member[labelKeyIsolation] != isolation || member[labelKeyServiceName] == "" {
			return nil, "", fmt.Errorf("inconsistent namespace group labels for %q", appID)
		}
		if member[labelSharedVirtualNetwork] == "true" {
			hasSecondary = true
			continue
		}
		if _, virtual := appconfig.VirtualNetwork(parseEntitlementsFromAnnotations(member)); virtual {
			if owner != "" {
				return nil, "", fmt.Errorf("app %q has multiple virtual namespace owners; redeploy the app group", appID)
			}
			owner = member[labelKeyServiceName]
		}
	}
	if owner == "" && hasSecondary {
		return nil, "", fmt.Errorf("app %q has no virtual namespace owner; redeploy the app group", appID)
	}
	// A late join may sort ahead of the service that created its namespace.
	if owner != "" {
		i := slices.Index(order, owner)
		copy(order[1:i+1], order[:i])
		order[0] = owner
	}
	return order, isolation, nil
}

// ensureGroupRestartAllowed prevents a stale monitor action from reviving an
// app after a user stop. Before teardown callers pass every member so an
// already-stopped group is left untouched. Before a start they pass only that
// member: a user stop persists the marker on every member, while appStopping
// covers teardown in progress, so checking the full group again would only add
// quadratic containerd metadata reads.
func (c *Client) ensureGroupRestartAllowed(ctx context.Context, appID string, serviceNames ...string) error {
	c.mu.Lock()
	stopping := c.appStopping[appID]
	c.mu.Unlock()
	if stopping {
		return fmt.Errorf("%w: %q", errAppStopping, appID)
	}
	for _, svc := range serviceNames {
		name := ContainerName(appID, svc)
		ctr, err := c.client.LoadContainer(ctx, name)
		if err != nil {
			return fmt.Errorf("RestartGroup: checking stop state for %q: %w", name, err)
		}
		labels, err := ctr.Labels(ctx)
		if err != nil {
			return fmt.Errorf("RestartGroup: reading stop state for %q: %w", name, err)
		}
		if labels[labelKeyStoppedByUser] == "true" {
			return fmt.Errorf("RestartGroup: app %q was explicitly stopped", appID)
		}
	}
	return nil
}

// refreshSecondaryNamespaces updates the stopped container's spec in place.
// Its writable snapshot and extensions belong to the app across restarts.
func (c *Client) refreshSecondaryNamespaces(ctx context.Context, name string, primaryPID uint32, isolation string) error {
	ctr, err := c.client.LoadContainer(ctx, name)
	if err != nil {
		return err
	}
	spec, err := ctr.Spec(ctx)
	if err != nil {
		return err
	}
	return refreshGroupJoin(ctx, ctr, spec, primaryPID, isolation)
}

func refreshGroupJoin(ctx context.Context, ctr containerd.Container, spec *specs.Spec, primaryPID uint32, isolation string) error {
	if spec == nil || spec.Linux == nil {
		return fmt.Errorf("missing Linux namespace configuration for %q", ctr.ID())
	}
	joins := &localoci.Spec{Linux: &localoci.Linux{}}
	anchors, err := localoci.JoinGroupNamespaces(joins, primaryPID, isolation)
	if err != nil {
		return err
	}
	defer func() {
		for _, f := range anchors {
			f.Close()
		}
	}()
	if !updateGroupNamespacePaths(spec.Linux, joins.Linux.Namespaces) {
		return nil
	}
	return ctr.Update(ctx, withUpdatedContainerSpec(spec))
}

// Preserve the other namespaces and all unrelated OCI configuration.
func updateGroupNamespacePaths(linux *specs.Linux, joins []localoci.LinuxNamespace) bool {
	changed := false
	for _, join := range joins {
		kind := specs.LinuxNamespaceType(join.Type)
		i := slices.IndexFunc(linux.Namespaces, func(n specs.LinuxNamespace) bool { return n.Type == kind })
		if i < 0 {
			linux.Namespaces = append(linux.Namespaces, specs.LinuxNamespace{Type: kind, Path: join.Path})
			changed = true
		} else if linux.Namespaces[i].Path != join.Path {
			linux.Namespaces[i].Path = join.Path
			changed = true
		}
	}
	return changed
}

// applyRestartPolicyLabel updates the restart policy label on an existing container.
func (c *Client) applyRestartPolicyLabel(ctx context.Context, container containerd.Container, restartPolicy *agentpb.RestartPolicy) error {
	return container.Update(ctx, func(ctx context.Context, client *containerd.Client, ctr *containers.Container) error {
		if ctr.Labels == nil {
			ctr.Labels = make(map[string]string)
		}
		policyStr := restartPolicyToLabel(restartPolicy)
		if policyStr != "" {
			ctr.Labels[labelKeyRestartPolicy] = policyStr
		} else {
			delete(ctr.Labels, labelKeyRestartPolicy)
		}
		return nil
	})
}

// streamOutput reads stdout/stderr from pipes and sends it to the output
// channel. It closes the channel when the task exits.
func (c *Client) streamOutput(
	ctx context.Context,
	task containerd.Task,
	exitStatusCh <-chan containerd.ExitStatus,
	outputCh chan<- services.ContainerOutput,
	appName string,
	nanAppID string,
	meshIngressRun uint64,
	outputOwner *taskOutputOwner,
	stdoutR, stderrR *io.PipeReader,
	stdoutW, stderrW *io.PipeWriter,
) {
	defer close(outputCh)
	// Keep ownership until terminal publication, replacement or deletion so events queued
	// through an output pump can still validate this run at publication time.

	// Read stdout and stderr concurrently.
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		streamReader(stdoutR, outputCh, func(data []byte) services.ContainerOutput {
			return services.ContainerOutput{Stdout: data}
		})
	}()

	go func() {
		defer wg.Done()
		streamReader(stderrR, outputCh, func(data []byte) services.ContainerOutput {
			return services.ContainerOutput{Stderr: data}
		})
	}()

	// Wait for the task to exit.
	exitStatus := <-exitStatusCh
	code, exitedAt, err := exitStatus.Result()
	// taskExited is true only once we know the process has actually
	// terminated (see the context.Canceled branch below, where it hasn't).
	// Gates the IO drain below: task.IO().Wait() blocks until the task's
	// stdio FIFOs reach EOF, which only happens once the process's fds
	// close — calling it while the container is genuinely still running
	// would hang this goroutine forever.
	taskExited := err == nil
	if taskExited {
		if outputOwner != nil {
			c.cleanupAppSecretMount(outputOwner.secretMount)
		}
		c.releaseExitedTaskNetwork(appName, meshIngressRun)
		if nanAppID != "" {
			go c.releaseNANAfterTaskExit(context.WithoutCancel(ctx), appName, nanAppID, meshIngressRun)
		}
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			// The wait was canceled because the RPC that started this monitor
			// ended — e.g. `wendy run --detach` returned and tore down its
			// deploy stream. The container keeps running; this is normal
			// teardown, not a task failure, so don't log it as an error — and
			// crucially, don't record an exit: the container is still up.
			c.logger.Debug("Stopped monitoring task exit (stream canceled)",
				zap.String("app_name", appName),
			)
		} else {
			c.logger.Error("Task exited with error",
				zap.String("app_name", appName),
				zap.Error(err),
			)
		}
	} else {
		c.logger.Info("Task exited",
			zap.String("app_name", appName),
			zap.Uint32("exit_code", code),
		)
	}

	if taskExited {
		// The exit status arriving does NOT mean containerd has finished
		// copying the task's stdout/stderr FIFOs into stdoutW/stderrW: that
		// copy runs on containerd's own goroutines (cio.copyIO), a path
		// independent of the process-exit signal task.Wait() delivers here.
		// For a container that prints one line and exits immediately — the
		// crash-loop case — that copy can still be in flight when the exit
		// status arrives, so closing stdoutW/stderrW right away can slam the
		// pipe shut before the in-flight Write() lands, silently dropping
		// the very output a crash-looping container needs most (live
		// symptom: `wendy device logs --tail` returned zero lines for an
		// actively crash-looping app). drainTaskIOThenClose waits for that
		// copy to finish before closing, mirroring the same fix already
		// applied to ExecContainer/ROS2 exec (proc.IO().Wait()) in this
		// package.
		drainTaskIOThenClose(task.IO(), stdoutW, stderrW)
	} else {
		// Task not confirmed exited (context.Canceled path, effectively
		// unreachable since taskCtx derives from context.Background() and is
		// never canceled): preserve prior behavior and close unconditionally
		// rather than risk blocking forever in task.IO().Wait().
		stdoutW.Close()
		stderrW.Close()
	}

	// Wait for readers to finish.
	wg.Wait()

	if taskExited {
		c.withTaskOutputOwner(appName, outputOwner, func() {
			// The task ended on its own (or was stopped): let go of its mount
			// namespace now, not on the next start's path, where closing a
			// dead container's last reference costs milliseconds. Run only
			// while this run is current, under the container's lifecycle lock,
			// so a replacement run's cover is never let go of.
			if outputOwner != nil && outputOwner.cameraShared {
				c.releaseCameraShares(appName)
			}
			recCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			c.recordContainerExit(recCtx, appName, int32(code), classifyExit(code, taskOOMKilled(recCtx, task)), exitedAt)
		})
	}
	outputCh <- c.taskOutputDone(appName, outputOwner)
}

// drainTaskIOThenClose blocks until taskIO's stdio copy goroutines (if any)
// have finished flushing container output into stdoutW/stderrW, then closes
// both writers. Must only be called once the task is confirmed to have
// exited — see the taskExited gate in streamOutput's caller — since
// taskIO.Wait() blocks until the underlying FIFOs reach EOF, which a still-
// running task never delivers. taskIO may be nil (some cio.IO
// implementations, e.g. NullIO, are legitimately IO-less).
func drainTaskIOThenClose(taskIO cio.IO, stdoutW, stderrW io.Closer) {
	if taskIO != nil {
		taskIO.Wait()
	}
	stdoutW.Close()
	stderrW.Close()
}

// resolveTargets resolves name to the containers it addresses:
//
//  1. a container whose ID equals name — a single-container app, or one service
//     addressed as "{appID}_{serviceName}"
//  2. containers whose labelKeyAppID equals name — every service in the group
//  3. neither — errdefs.ErrNotFound
//
// Container IDs are unique within the namespace, so rule 1 has at most one hit.
// appID is the label-derived group identity; wholeApp reports whether name
// addressed every container in the group.
//
// Caller must hold c.mu. ctx must already have the containerd namespace set.
func (c *Client) resolveTargets(ctx context.Context, name string) (ctrs []containerd.Container, appID string, wholeApp bool, err error) {
	// name reaches the containerd filter expression via containersForApp
	// (SOC2-CC6, ISO27001-A.8, NIST-SI-10).
	if verr := appconfig.ValidateAppID(name); verr != nil {
		return nil, "", false, fmt.Errorf("invalid app name: %w", verr)
	}

	ctr, loadErr := c.client.LoadContainer(ctx, name)
	switch {
	case loadErr == nil:
		// The "default" namespace is shared with anything else that speaks to
		// containerd, so an ID match alone is not proof this is ours: require
		// the app-id label (SOC2-CC6, NIST-AC-3, ISO27001-A.8).
		if id, ok := c.wendyAppIDOf(ctx, ctr); ok {
			group, groupErr := c.containersForApp(ctx, id)
			if groupErr != nil {
				return nil, "", false, groupErr
			}
			return []containerd.Container{ctr}, id, len(group) <= 1, nil
		}
		// Unlabelled or foreign: fall through, which reports NotFound.
	case !errdefs.IsNotFound(loadErr):
		// A real lookup failure must not be laundered into NotFound.
		return nil, "", false, fmt.Errorf("loading container %q: %w",
			sanitizeForLog(name, 253), loadErr)
	}

	group, err := c.containersForApp(ctx, name)
	if err != nil {
		return nil, "", false, err
	}
	if len(group) == 0 {
		return nil, "", false, fmt.Errorf("%w: no app or service named %q",
			errdefs.ErrNotFound, sanitizeForLog(name, 253))
	}
	return group, name, true, nil
}

// wendyAppIDOf returns ctr's group identity from its app-id label, and whether
// ctr is Wendy-managed at all. The container ID cannot stand in for a missing
// label: '_' is legal inside an appID, so "myapp_alpha" is ambiguous. Labels are
// external state, so the value is re-validated (SOC2-CC6, NIST-SI-10).
func (c *Client) wendyAppIDOf(ctx context.Context, ctr containerd.Container) (string, bool) {
	labels, err := ctr.Labels(ctx)
	if err != nil {
		return "", false
	}
	id := labels[labelKeyAppID]
	if id == "" || appconfig.ValidateAppID(id) != nil {
		return "", false
	}
	return id, true
}

// containersForApp returns all Wendy-managed containers whose labelKeyAppID
// label equals appID. Both single-container apps (one container) and
// multi-service apps (one container per service) are found this way, with no
// dependency on container-name conventions.
// ctx must already have the containerd namespace set.
func (c *Client) containersForApp(ctx context.Context, appID string) ([]containerd.Container, error) {
	// Defence-in-depth: re-validate appID at the injection site so that a future
	// caller that bypasses the RPC entry-point validation cannot inject into the
	// containerd filter expression (SOC2-CC6, ISO27001-A.8, NIST-SI-10).
	// ValidateAppID allows only [a-zA-Z0-9._-], none of which are special in
	// the containerd filter grammar, so %q quoting is safe for this character set.
	if err := appconfig.ValidateAppID(appID); err != nil {
		return nil, fmt.Errorf("containersForApp: invalid appID: %w", err)
	}
	all, err := c.client.Containers(ctx, fmt.Sprintf("labels.%q==%q", labelKeyAppID, appID))
	if err != nil {
		return nil, fmt.Errorf("listing containers for app %q: %w", appID, err)
	}
	// Post-filter in Go to confirm the label value matches exactly, providing
	// defence-in-depth against any future filter grammar edge case.
	// Use a fresh slice — reusing all[:0] would alias the backing array and
	// risk reading overwritten elements during the range loop (SOC2-CC6).
	var ctrs, secondaries []containerd.Container
	for _, ctr := range all {
		labels, lerr := ctr.Labels(ctx)
		if lerr != nil && !errdefs.IsNotFound(lerr) {
			return nil, fmt.Errorf("reading app ownership of %q: %w", ctr.ID(), lerr)
		}
		if lerr != nil || labels[labelKeyAppID] != appID {
			continue
		}
		// An operator starting a stopped group must start its virtual owner
		// before any service whose OCI spec joins that owner's namespaces.
		if labels[labelSharedVirtualNetwork] == "true" {
			secondaries = append(secondaries, ctr)
		} else {
			ctrs = append(ctrs, ctr)
		}
	}
	return append(ctrs, secondaries...), nil
}

// ContainerIDsForApp returns the containerd container IDs for all services
// belonging to appID. Single-container apps return one ID; multi-service apps
// return one ID per service. The service layer uses this to mark each
// container in the monitor before issuing a stop or delete.
func (c *Client) ContainerIDsForApp(ctx context.Context, appID string) ([]string, error) {
	ctx = c.withNamespace(ctx)
	ctrs, err := c.containersForApp(ctx, appID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(ctrs))
	for i, ctr := range ctrs {
		ids[i] = ctr.ID()
	}
	return ids, nil
}

// ResolveAppContainerIDs returns the container IDs addressed by name. See
// resolveTargets.
func (c *Client) ResolveAppContainerIDs(ctx context.Context, name string) ([]string, error) {
	ctx = c.withNamespace(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	ctrs, _, _, err := c.resolveTargets(ctx, name)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(ctrs))
	for i, ctr := range ctrs {
		ids[i] = ctr.ID()
	}
	return ids, nil
}

// stopOne stops the task for a single container.
// ctx must already have the containerd namespace set.
func (c *Client) stopOne(ctx context.Context, containerID string) error {
	// Deny remote sessions as soon as stop begins, including when the task
	// already exited and the network teardown below has no task to inspect.
	c.releaseMeshIngress(containerID)
	container, err := c.client.LoadContainer(ctx, containerID)
	if err != nil {
		return fmt.Errorf("loading container %q: %w", containerID, err)
	}

	// Explicit stop is a lifecycle boundary: unlike crash-monitor restart or a
	// compatible redeploy, it must release the retained namespace and all CNI,
	// DNS, and mesh state even when the task has already exited.
	labels, labelErr := container.Labels(ctx)
	if labelErr != nil {
		return labelErr
	}
	owner, service := labels[labelKeyAppID], labels[labelKeyServiceName]
	c.mu.Lock()
	previousIP := c.serviceIPs[owner][service]
	c.mu.Unlock()
	if err := c.retireMeshNetwork(containerID, labels, previousIP); err != nil {
		return fmt.Errorf("retiring stopped app network: %w", err)
	}
	c.mu.Lock()
	c.forgetRetiredMeshIP(labels)
	// A stopped service leaves its app's hosts file before its address is
	// released below.
	c.dropServiceAddressLocked(ctx, containerID, labels)
	c.mu.Unlock()
	spec, _ := container.Spec(ctx)
	desiredNetworkIdentity, _ := networkIdentityFromLabels(labels)
	releasedSandbox := c.destroyNetworkSandbox(ctx, containerID)
	if !releasedSandbox {
		releasedSandbox = c.purgePersistedNetworkSandbox(ctx, container, labels, spec)
	}
	var clearSandboxErr error
	if releasedSandbox {
		if err := c.persistNetworkNamespace(ctx, container, "", desiredNetworkIdentity, ""); err != nil {
			clearSandboxErr = fmt.Errorf("clearing reusable network namespace for %q: %w", containerID, err)
			c.logger.Warn("Failed to clear reusable network metadata; continuing task termination", zap.String("container_id", containerID), zap.Error(err))
		}
	}

	task, err := container.Task(ctx, nil)
	if err != nil {
		if errdefs.IsNotFound(err) {
			// No task: a namespace held for its last run, if any, goes too.
			if sharesCamera(labels) {
				c.releaseCameraShares(containerID)
			}
			if _, meshApp := findMeshEntitlement(networkWiringEntitlements(labels)); meshApp && !releasedSandbox {
				if err := c.CNIDel(ctx, owner, containerID, networkSandboxPath(containerID)); err != nil {
					return errors.Join(clearSandboxErr, err)
				}
			}
			return errors.Join(clearSandboxErr, c.cleanupContainerSecrets(ctx, container)) // No task running.
		}
		return errors.Join(clearSandboxErr, fmt.Errorf("getting task for %q: %w", containerID, err))
	}

	// For containers with bridge wiring — multi-service isolated app services
	// and single-service bridge-mode apps, per needsCNIBridgeWiring — call CNI
	// DEL while the task's network namespace still exists (the PID is live, so
	// /proc/PID/ns/net is valid). After SIGTERM/SIGKILL the netns reference
	// disappears. CNI DEL is best-effort — failure is logged but does not
	// block the stop path.
	if appID, svcName, parseErr := containerOwnerFromLabels(containerID, labels); parseErr == nil {
		var entitlements []appconfig.Entitlement
		c.mu.Lock()
		isolation := c.getIsolation(appID)
		c.mu.Unlock()
		if labels, lerr := container.Labels(ctx); lerr == nil {
			entitlements = networkWiringEntitlements(labels)
			// Prefer this container's own persisted label
			// (labelKeyIsolation, written at create) over the in-memory
			// c.appIsolation cache. The cache is only best-effort rebuilt
			// from container labels at agent boot (rebuildCachesFromLabels);
			// if that warm-up missed this appID, c.getIsolation silently
			// returns "" and needsCNIBridgeWiring below would wrongly skip
			// CNI DEL / DNS-listener release / mesh egress teardown for a
			// container that is actually isolated — leaking its IP,
			// iptables rules, and DNS refcount until agent restart. The
			// label is written once at create and never goes stale, so it
			// is authoritative here even when the cache is not.
			if iso, ok := labels[labelKeyIsolation]; ok {
				isolation = iso
			}
		}

		if needsCNIBridgeWiring(isolation, svcName, entitlements) && !releasedSandbox {
			netnsPath := fmt.Sprintf("/proc/%d/ns/net", task.Pid())
			if cniErr := c.CNIDel(ctx, appID, containerID, netnsPath); cniErr != nil {
				c.logger.Warn("CNI DEL failed during stop (non-fatal)",
					zap.String("container_id", containerID), zap.Error(cniErr))
			}

			// Release the gateway DNS listener reference this container held,
			// if any (see needsGatewayDNS / ensureMeshDNS in StartContainer).
			// releaseMeshDNS is idempotent (held-map guarded), so calling it
			// here AND from teardownMeshEgress below for a meshed app is safe —
			// the second call is a no-op.
			if needsGatewayDNS(isolation, entitlements) {
				c.releaseMeshDNS(containerID, appID)
			}
		}
	}

	// Ordinary apps receive group-wide TERM and bounded escalation so no
	// descendant retains devices/ports. FastRPC NPU apps must instead let their
	// owner release SDK resources before descendants exit.
	var stopErr error
	if entitlementsContain(parseEntitlementsFromAnnotations(labels), appconfig.EntitlementNPU) && specMayUseFastRPC(spec) {
		stopErr = c.terminateNPUTask(ctx, task, containerID)
	} else {
		stopErr = c.terminateTask(ctx, task, containerID, syscall.SIGTERM, stopGracePeriod, killWaitTimeout)
	}
	if stopErr != nil {
		return errors.Join(clearSandboxErr, stopErr)
	}
	// The task is gone: let go of the mount namespace its start's cover took.
	// A failed stop returned above, so a task still running keeps it.
	if sharesCamera(labels) {
		c.releaseCameraShares(containerID)
	}

	if c.proxyManager != nil {
		_ = c.proxyManager.Stop(containerID)
	}
	_ = c.avahiManager.Stop(containerID)

	clearSandboxErr = errors.Join(clearSandboxErr, c.cleanupContainerSecrets(ctx, container))
	c.logger.Info("Container stopped", zap.String("container_id", containerID))

	// Recompute camera-loopback nodes/consumers from truth now that this
	// container is no longer running: it may have just dropped out of the
	// entitled-and-running set (see StartContainer for the WithoutCancel/go
	// rationale).
	go c.SyncCameraLoopbacks(context.WithoutCancel(ctx))

	return clearSandboxErr
}

// StopContainer stops the containers addressed by name: a bare appID stops
// every service, "{appID}_{serviceName}" stops one. See resolveTargets.
// appStopping closes the gap between the container-list snapshot and the stop
// loop; resolved per-container network locks then drain any start already in
// flight before CNI teardown begins (TOCTOU, SOC2-CC6, NIST-AC-4).
func (c *Client) StopContainer(ctx context.Context, name string) error {
	ctx = c.withNamespace(ctx)
	unlockNetwork := c.lockNetworkOperation(name)
	defer unlockNetwork()

	// Hold mutex only long enough to enumerate containers and resolve stop order.
	// Releasing before stopOne prevents holding c.mu across potentially long
	// blocking I/O (SIGTERM wait, 10 s timeout), which would starve concurrent
	// StartContainer / CreateContainerWithProgress calls (SOC2-CC6, NIST-AC-3).
	c.mu.Lock()
	ctrs, appID, wholeApp, err := c.resolveTargets(ctx, name)
	if err != nil {
		c.mu.Unlock()
		return err
	}
	nanEntitled := false
	for _, ctr := range ctrs {
		if labels, labelErr := ctr.Labels(ctx); labelErr == nil && hasNANEntitlement(parseEntitlementsFromAnnotations(labels)) {
			nanEntitled = true
		}
	}
	if c.appStopping[appID] {
		c.mu.Unlock()
		return fmt.Errorf("%w: %q", errAppStopping, appID)
	}
	stopOrder := c.resolveStopOrder(ctx, appID, ctrs)
	// Mark app as stopping before releasing the mutex so any concurrent
	// CreateContainerWithProgress call will see it and abort (SOC2-CC6, NIST-AC-3).
	if c.appStopping == nil {
		c.appStopping = make(map[string]bool)
	}
	c.appStopping[appID] = true
	c.mu.Unlock()
	// The cleanup section at the end clears appStopping. If a panic skips it
	// (the gRPC interceptor recovers it), clear it here, or every later stop and
	// delete of this app is refused until the agent restarts (WDY-3835). Only
	// on that path: a late delete after normal cleanup could wipe the flag of a
	// concurrent stop that has since claimed the app.
	appStoppingCleared := false
	defer func() {
		if !appStoppingCleared {
			c.mu.Lock()
			delete(c.appStopping, appID)
			c.mu.Unlock()
		}
	}()

	// A whole-app operation is keyed by bare appID, while service starts and
	// creates are keyed by concrete container ID. Hold every member key for the
	// remainder of teardown so CNI ADD/CHECK/DEL cannot overlap this group stop.
	unlockTargets := c.lockAdditionalNetworkOperations(name, stopOrder)
	defer unlockTargets()

	// Pause the restart monitor for every container about to be stopped, for
	// the whole rest of this function: without it, a crash-looping member's
	// automatic restart can race stopOne's kill+delete below and wedge the
	// stop (same "cannot delete running task: failed precondition" race as
	// the replace path in CreateContainerWithProgress).
	resumeFns := make([]func(), 0, len(stopOrder))
	for _, ctrID := range stopOrder {
		resumeFns = append(resumeFns, c.suppressRestarts(ctrID))
	}
	defer func() {
		for _, resume := range resumeFns {
			resume()
		}
	}()

	var errs []error
	for _, ctrID := range stopOrder {
		if err := c.stopOne(ctx, ctrID); err != nil {
			c.logger.Error("Failed to stop service container",
				zap.String("container_id", ctrID),
				zap.Error(err))
			errs = append(errs, err)
		}
	}

	// Per-app state is only released once the whole group is stopped; siblings
	// still need it.
	if wholeApp {
		// Re-enumerate to catch any containers that appeared after
		// resolveStopOrder snapshotted the list (e.g. a concurrent StartContainer
		// mid-CNI-ADD). stopOne is idempotent for already-stopped containers.
		// appStopping is still set during this sweep to block new concurrent creates.
		if lateCtrs, lateErr := c.containersForApp(ctx, appID); lateErr == nil && len(lateCtrs) > 0 {
			for _, ctr := range lateCtrs {
				if stopErr := c.stopOne(ctx, ctr.ID()); stopErr != nil {
					c.logger.Error("StopContainer: failed to stop late-appearing container",
						zap.String("container_id", ctr.ID()), zap.Error(stopErr))
					errs = append(errs, stopErr)
				}
			}
		}
	}
	if nanEntitled {
		if nanErr := c.releaseNANIfIdle(ctx, appID); nanErr != nil {
			errs = append(errs, fmt.Errorf("cleaning up app NAN data interface: %w", nanErr))
		}
	}

	// Release per-app metadata in one atomic section AFTER the late sweep, so
	// no partial-state window exists between metadata deletion and appStopping
	// clearance. Concurrent CreateContainerWithProgress remains blocked (via
	// appStopping) until this section completes (SOC2-CC6, NIST-AC-3, NIST-SI-16,
	// ISO27001-A.8, SOC2-CC8/ISO27001-A.12 unbounded-growth prevention).
	c.mu.Lock()
	// A failed retirement must retain its cached ownership for the retry.
	// Dropping the whole group here would turn a missing-lease refusal into
	// apparently fresh state on the next stop, and discard live siblings' data.
	if wholeApp && len(errs) == 0 {
		c.clearPrimaryPID(appID)
		delete(c.appServices, appID)
		delete(c.appIsolation, appID)
		delete(c.serviceIPs, appID)
		delete(c.serviceIPsLoaded, appID)
	}
	delete(c.appStopping, appID)
	appStoppingCleared = true
	c.mu.Unlock()

	return errors.Join(errs...)
}

// resolveStopOrder returns container IDs in reverse dependency order (dependents first).
// Falls back to arbitrary order for single-container apps or unknown graphs.
// Caller must hold c.mu.
func (c *Client) resolveStopOrder(ctx context.Context, appID string, ctrs []containerd.Container) []string {
	if len(ctrs) <= 1 {
		ids := make([]string, len(ctrs))
		for i, ctr := range ctrs {
			ids[i] = ctr.ID()
		}
		return ids
	}

	services := c.appServices[appID]
	if len(services) == 0 {
		ids := make([]string, len(ctrs))
		for i, ctr := range ctrs {
			ids[i] = ctr.ID()
		}
		return ids
	}

	// Build serviceName→containerID map from containerd labels.
	svcToID := make(map[string]string, len(ctrs))
	for _, ctr := range ctrs {
		labels, err := ctr.Labels(ctx)
		if err != nil {
			continue
		}
		if svcName := labels[labelKeyServiceName]; svcName != "" {
			svcToID[svcName] = ctr.ID()
		}
	}

	ordered, err := appconfig.ServiceTopoOrder(services)
	if err != nil {
		c.logger.Warn("resolveStopOrder: topo sort failed, using arbitrary order",
			zap.String(logfields.AppID, appID), zap.Error(err))
		ids := make([]string, len(ctrs))
		for i, ctr := range ctrs {
			ids[i] = ctr.ID()
		}
		return ids
	}

	// Reverse for stop order: dependents first, then dependencies.
	result := make([]string, 0, len(ctrs))
	for i := len(ordered) - 1; i >= 0; i-- {
		if id, ok := svcToID[ordered[i]]; ok {
			result = append(result, id)
		}
	}
	return result
}

// sharedSHMPath returns the host-side shared memory directory for a shared-ipc
// app group after validating the app ID. It does NOT create the directory — use
// ensureSharedSHM for that. Its presence on disk is the agent's signal that an
// app group runs with shared-ipc isolation.
func sharedSHMPath(appID string) (string, error) {
	if err := appconfig.ValidateAppID(appID); err != nil {
		return "", fmt.Errorf("sharedSHMPath: %w", err)
	}
	return "/run/wendy/shm/" + appID, nil
}

// ensureSharedSHM creates the host-side shared memory directory for a
// shared-ipc app group. Returns the path so it can be bind-mounted.
func ensureSharedSHM(appID string) (string, error) {
	path, err := sharedSHMPath(appID)
	if err != nil {
		return "", err
	}
	// Lock the OS thread so that the umask change below is thread-local and
	// does not race with other goroutines on the same process (SOC2-CC6,
	// NIST-SC-7, ISO27001-A.8). Without this, a permissive umask could widen
	// 0o1770 → 0o1750 or looser during the MkdirAll call, creating a window
	// before the subsequent Chmod during which the directory is accessible to
	// unintended users.
	// 0o1700: owner-only sticky directory. The agent runs as root (uid 0) and
	// is the sole writer; group/other bits are cleared so no GID-0 sibling
	// daemon can traverse or modify the shm tree (SOC2-CC6, NIST-AC-3,
	// ISO27001-A.9). The sticky bit prevents any in-container process from
	// unlinking entries owned by a different container even if it somehow
	// gains access to the host mount.
	runtime.LockOSThread()
	oldUmask := syscall.Umask(0)
	mkdirErr := os.MkdirAll(path, 0o1700)
	syscall.Umask(oldUmask)
	runtime.UnlockOSThread()
	if mkdirErr != nil {
		return "", fmt.Errorf("creating shared shm dir %q: %w", path, mkdirErr)
	}
	// Explicit Chmod to handle the case where the directory already existed
	// with looser permissions (MkdirAll is a no-op for existing dirs).
	if err := os.Chmod(path, 0o1700); err != nil {
		return "", fmt.Errorf("setting permissions on shared shm dir %q: %w", path, err)
	}
	return path, nil
}

// deleteOne kills any running task, deletes a single container and its
// snapshot, and stops the D-Bus proxy. It returns the image name so the caller
// can batch image deletions across services. ctx must have the namespace set
// and the caller must hold c.mu.
func (c *Client) deleteOne(ctx context.Context, ctr containerd.Container, wantImg bool) (imgName string, err error) {
	c.releaseMeshIngress(ctr.ID())
	// Delete may be called without StopContainer first. Release an owned
	// reusable sandbox even when there is no live task left to provide a procfs
	// namespace path.
	persistedLabels, labelErr := ctr.Labels(ctx)
	if labelErr != nil {
		return "", labelErr
	}
	owner, service := persistedLabels[labelKeyAppID], persistedLabels[labelKeyServiceName]
	if err := c.retireMeshNetwork(ctr.ID(), persistedLabels, c.serviceIPs[owner][service]); err != nil {
		return "", fmt.Errorf("retiring deleted app network: %w", err)
	}
	c.forgetRetiredMeshIP(persistedLabels)
	// As in stopOne: out of the hosts file before the address is released.
	c.dropServiceAddressLocked(ctx, ctr.ID(), persistedLabels)
	persistedSpec, _ := ctr.Spec(ctx)
	releasedSandbox := c.destroyNetworkSandbox(ctx, ctr.ID())
	if !releasedSandbox {
		releasedSandbox = c.purgePersistedNetworkSandbox(ctx, ctr, persistedLabels, persistedSpec)
	}
	// Security-rule retirement above is independent of releasedSandbox: a
	// mesh app's persisted CNI result is recovery proof, not a retained
	// namespace that has already performed complete egress teardown.
	// Mesh/bridge teardown for delete-without-stop: `wendy device apps remove`
	// on a RUNNING meshed or bridge-mode app goes DeleteContainer → deleteOne
	// without ever passing through stopOne, which would otherwise leak the
	// DNS-listener refcount and the ACCEPT/REDIRECT iptables rules for this
	// container's IP until agent restart. Mirrors the stopOne teardown block;
	// safe to run after a stop too — teardownMeshEgress and releaseMeshDNS are
	// both idempotent (rule removal tolerates absent rules; the DNS release is
	// guarded by the held map), so a stopOne-then-deleteOne sequence releases
	// exactly once. c.serviceIPs is read without locking because deleteOne's
	// only caller, DeleteContainer, holds c.mu for its full duration.
	// isolation is read from the container's own persisted label
	// (labelKeyIsolation) rather than c.getIsolation's in-memory cache, for
	// the same reason as stopOne above: the cache is only best-effort warmed
	// at boot, and a miss there must not silently skip CNI DEL / DNS release
	// / mesh teardown for a container that is actually isolated.
	appID, svcName, parseErr := containerOwnerFromLabels(ctr.ID(), persistedLabels)
	var entitlements []appconfig.Entitlement
	isolation := c.getIsolation(appID)
	needsBridge := false
	if parseErr == nil {
		if labels, lerr := ctr.Labels(ctx); lerr == nil {
			entitlements = networkWiringEntitlements(labels)
			if iso, ok := labels[labelKeyIsolation]; ok {
				isolation = iso
			}
		}
		needsBridge = needsCNIBridgeWiring(isolation, svcName, entitlements)
	}
	if needsBridge && !releasedSandbox {
		if needsGatewayDNS(isolation, entitlements) {
			c.releaseMeshDNS(ctr.ID(), appID)
		}
	}

	if task, taskErr := ctr.Task(ctx, nil); taskErr == nil {
		// CNI DEL while the task's network namespace still exists (mirrors
		// stopOne): deleteOne is DeleteContainer's only path for a container
		// that was never explicitly stopped first (`wendy device apps remove`
		// on a running app), so without this the CNI bridge plugin's host-local
		// IPAM allocation for this exact container ID leaks forever — the next
		// create for the same appID/serviceName then fails CNI ADD with
		// "duplicate allocation is not allowed" (WDY mesh: found via repeated
		// remove+redeploy cycles during RemoteCam demo debugging).
		if needsBridge && !releasedSandbox {
			netnsPath := fmt.Sprintf("/proc/%d/ns/net", task.Pid())
			if cniErr := c.CNIDel(ctx, appID, ctr.ID(), netnsPath); cniErr != nil {
				c.logger.Warn("CNI DEL failed during delete (non-fatal)",
					zap.String("container_id", ctr.ID()), zap.Error(cniErr))
			}
		}
		if termErr := c.terminateTask(ctx, task, ctr.ID(), syscall.SIGKILL, killWaitTimeout, killWaitTimeout); termErr != nil {
			// Keep going: the container Delete below surfaces a meaningful
			// error if the task record is truly stuck, but log the root cause
			// so leaked processes are attributable (WDY-1818).
			c.logger.Warn("Failed to delete task during container delete",
				zap.String("container_id", ctr.ID()),
				zap.Error(termErr))
		}
	} else if !errdefs.IsNotFound(taskErr) {
		return "", fmt.Errorf("checking task before IPAM release: %w", taskErr)
	} else if _, meshApp := findMeshEntitlement(entitlements); meshApp && !releasedSandbox {
		if err := c.CNIDel(ctx, appID, ctr.ID(), networkSandboxPath(ctr.ID())); err != nil {
			return "", err
		}
	}
	if wantImg {
		if img, imgErr := ctr.Image(ctx); imgErr == nil {
			imgName = img.Name()
		}
	}
	if err := ctr.Delete(ctx, containerd.WithSnapshotCleanup); err != nil {
		if errdefs.IsNotFound(err) && sharesCamera(persistedLabels) {
			// Deleted meanwhile by someone else: its shares still go.
			c.removeCameraShares(ctr.ID())
		}
		return "", fmt.Errorf("deleting container %q: %w", ctr.ID(), err)
	}
	if persistedSpec != nil {
		c.cleanupAppSecretMount(persistedSpec.Annotations[secretMountAnnotation])
	}
	// Every delete removes a sharing container's shares here, without waiting
	// for its nodes to go; a sync would otherwise keep them for a minute.
	if sharesCamera(persistedLabels) {
		c.removeCameraShares(ctr.ID())
	}
	c.forgetTaskOutput(ctr.ID(), nil)
	if c.proxyManager != nil {
		if proxyErr := c.proxyManager.Stop(ctr.ID()); proxyErr != nil {
			c.logger.Warn("Failed to stop D-Bus proxy",
				zap.String("container_id", ctr.ID()),
				zap.Error(proxyErr))
		}
	}
	if avahiErr := c.avahiManager.Stop(ctr.ID()); avahiErr != nil {
		c.logger.Warn("Failed to stop avahi bridge",
			zap.String("container_id", ctr.ID()),
			zap.Error(avahiErr))
	}
	c.reconcileLANReplyGuards(ctx)
	c.logger.Info("Container deleted", zap.String("container_id", ctr.ID()))
	return imgName, nil
}

// releaseSocketsAfterDelete gives back the per-app socket ownership held by the
// containers DeleteContainer just removed.
//
// wholeApp means the delete addressed every container of the app, so the whole
// socket goes: ReleaseApp drops all owners at once and removes the directory.
//
// When it does NOT, one service of a multi-service app was deleted by name and
// the app's other services still hold the socket. Releasing only on wholeApp
// left that service registered as an owner forever, which matters because the
// socket's owner set is what an app's allowlist union is computed from: the
// union stayed as wide as the deleted service made it until the agent
// restarted. Release names the departing service so the owner set narrows
// immediately, and the socket survives for the services that remain.
//
// Nothing is released when a delete partially failed: a container that is still
// there is still an owner.
func (c *Client) releaseSocketsAfterDelete(appID string, deletedServices []string, wholeApp, allDeleted bool) {
	if !allDeleted {
		return
	}
	if wholeApp {
		if c.worldSocketProvider != nil {
			c.worldSocketProvider.ReleaseApp(appID)
		}
		if c.systemAPISocketProvider != nil {
			c.systemAPISocketProvider.ReleaseApp(appID)
		}
		if c.dataSocketProvider != nil {
			c.dataSocketProvider.ReleaseApp(appID)
		}
		return
	}
	for _, serviceName := range deletedServices {
		if c.systemAPISocketProvider != nil {
			c.systemAPISocketProvider.Release(appID, serviceName)
		}
		if c.dataSocketProvider != nil {
			c.dataSocketProvider.Release(appID, serviceName)
		}
	}
}

// DeleteContainer deletes all containers belonging to appID. For multi-service
// apps all service containers are removed. When deleteImage is true, each
// distinct image is deleted once (services sharing an image are handled safely).
func (c *Client) DeleteContainer(ctx context.Context, name string, deleteImage bool) error {
	unlockNetwork := c.lockNetworkOperation(name)
	defer unlockNetwork()
	c.mu.Lock()

	ctx = c.withNamespace(ctx)
	// A bare appID deletes every service; "{appID}_{serviceName}" deletes one.
	ctrs, appID, wholeApp, err := c.resolveTargets(ctx, name)
	if err != nil {
		c.mu.Unlock()
		return err
	}
	nanEntitled := false
	for _, ctr := range ctrs {
		if labels, labelErr := ctr.Labels(ctx); labelErr == nil && hasNANEntitlement(parseEntitlementsFromAnnotations(labels)) {
			nanEntitled = true
		}
	}
	if c.appStopping[appID] {
		c.mu.Unlock()
		return fmt.Errorf("%w: %q", errAppStopping, appID)
	}
	if c.appStopping == nil {
		c.appStopping = make(map[string]bool)
	}
	c.appStopping[appID] = true
	c.mu.Unlock()

	containerIDs := make([]string, 0, len(ctrs))
	for _, ctr := range ctrs {
		containerIDs = append(containerIDs, ctr.ID())
	}
	// See StopContainer: the bare group key alone does not serialize against
	// per-service create/start operations. Acquire all concrete member keys
	// before re-taking c.mu, preserving network-lock -> c.mu ordering.
	unlockTargets := c.lockAdditionalNetworkOperations(name, containerIDs)
	defer unlockTargets()

	c.mu.Lock()
	defer func() {
		delete(c.appStopping, appID)
		c.mu.Unlock()
	}()

	seen := make(map[string]bool)
	var errs []error
	var deletedServices []string
	for _, ctr := range ctrs {
		// Read the service label before the container is gone: it is the only
		// record of which socket owner this container was, and releaseSockets
		// below needs it.
		serviceName := ""
		var deletedWorldGeneration uint64
		if labels, labelErr := ctr.Labels(ctx); labelErr == nil {
			serviceName = labels[labelKeyServiceName]
			deletedWorldGeneration, _ = worldGenerationFromLabels(labels)
		}
		imgName, delErr := c.deleteOne(ctx, ctr, deleteImage)
		if delErr != nil {
			c.logger.Error("Failed to delete service container",
				zap.String("container_id", ctr.ID()),
				zap.Error(delErr))
			errs = append(errs, delErr)
			continue
		}
		if deletedWorldGeneration != 0 && c.worldSocketProvider != nil {
			c.worldSocketProvider.Release(appID, serviceName, deletedWorldGeneration)
		}
		deletedServices = append(deletedServices, serviceName)
		if imgName != "" && !seen[imgName] {
			seen[imgName] = true
			imgSvc := c.client.ImageService()
			if err := delivery.Direct(c.deliverySource, func() error {
				return imgSvc.Delete(ctx, imgName)
			}); err != nil && !errdefs.IsNotFound(err) {
				c.logger.Warn("Failed to delete image", zap.String("image", imgName), zap.Error(err))
			} else {
				c.logger.Info("Image deleted", zap.String("image", imgName))
			}
		}
	}
	c.releaseSocketsAfterDelete(appID, deletedServices, wholeApp, len(errs) == 0)
	if nanEntitled && len(deletedServices) > 0 {
		c.mu.Unlock()
		nanErr := c.releaseNANIfIdle(ctx, appID)
		c.mu.Lock()
		if nanErr != nil {
			errs = append(errs, fmt.Errorf("cleaning up app NAN data interface: %w", nanErr))
		}
	}

	// Recompute camera-loopback nodes/consumers from truth now that some or
	// all of this app's containers are gone (unconditional: even a partial
	// delete removed real containers, so the entitled-and-running set may
	// have changed regardless of errs — see StartContainer for the
	// WithoutCancel/go rationale).
	go c.SyncCameraLoopbacks(context.WithoutCancel(ctx))
	if wholeApp && len(errs) == 0 && c.sketches != nil {
		go c.sketches.ForgetApp(context.WithoutCancel(ctx), appID)
	}

	return errors.Join(errs...)
}

// ListContainers lists all Wendy-managed apps. Multi-service apps (whose
// container IDs follow the {appID}_{serviceName} convention) are grouped under
// their bare appID: the aggregate entry is RUNNING if any service is running,
// and AppContainer.Services is populated with one ServiceEntry per service so
// callers can display individual service state. This ensures that
// stop/start/remove — which address by appID — operate on the same granularity
// shown in the list and picker.
// ListBootContainers returns the containers that should be (re)started when the
// agent boots: every Wendy container whose restart policy keeps it running
// (anything other than "no") and that was NOT explicitly stopped by the user.
// The returned Name is the containerd container ID (the key the restart monitor
// uses — bare appID for single-container apps, "{appID}_{serviceName}" for
// services). An absent/empty restart-policy label is treated as keep-running, so
// apps deployed with the default policy come back on boot.
func (c *Client) ListBootContainers(ctx context.Context) ([]services.BootContainer, error) {
	ctx = c.withNamespace(ctx)

	ctrs, err := c.client.Containers(ctx, fmt.Sprintf("labels.%q", labelKeyAppVersion))
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}

	var result []services.BootContainer
	for _, ctr := range ctrs {
		info, err := ctr.Info(ctx)
		if err != nil {
			c.logger.Warn("Failed to get container info", zap.String("id", ctr.ID()), zap.Error(err))
			continue
		}

		// An agent-only restart leaves containerd tasks running, but Close stops
		// the agent-owned xdg-dbus-proxy processes. Restore the socket in the
		// persisted bind-mount source even when the monitor will not restart the
		// already-running task.
		running := c.containerIsRunning(ctx, ctr)
		if running {
			if err := c.restoreRunningTaskResources(ctx, ctr); err != nil {
				c.logger.Error("Could not restore running container start resources", zap.String("id", ctr.ID()), zap.Error(err))
			}
		}

		// Rehydrate c.appIsolation from the persisted label BEFORE the monitor's
		// planRestartActions runs GroupRestartAppID/RestartGroup for this
		// container, so the reboot restart path sees the isolation mode this
		// container was created with instead of the empty in-memory default
		// (WDY reboot-fix). Best-effort: an unlabelled or malformed appID just
		// skips hydration for this one container; it must never fail the whole
		// reconcile.
		if appID := info.Labels[labelKeyAppID]; appID != "" && appconfig.ValidateAppID(appID) == nil {
			c.hydrateIsolation(appID, info.Labels)
		} else {
			c.logger.Warn("ListBootContainers: missing/invalid app id label, skipping isolation hydration",
				zap.String("id", ctr.ID()))
		}
		// Restart intent does not remove resources from an already-running task.
		// Recover its verified mesh grants and gateway DNS even for --no-restart.
		if running {
			c.rehydrateRunningMeshIngress(ctx, ctr, info.Labels)
		}

		if info.Labels[labelKeyStoppedByUser] == "true" {
			continue // user stopped it on purpose — stay down across reboot
		}
		policy, maxRetries := parseRestartPolicyLabel(info.Labels[labelKeyRestartPolicy])
		if policy == "no" {
			continue // opted out of auto-restart (e.g. wendy run --no-restart)
		}
		result = append(result, services.BootContainer{
			Name:          ctr.ID(),
			RestartPolicy: policy,
			MaxRetries:    maxRetries,
		})
	}
	return result, nil
}

// rehydrateRunningMeshIngress covers an agent-only restart, which leaves
// containerd tasks and their bridge namespaces running. This also restores
// gateway DNS for bridge tasks. A persisted label is not enough to authorize
// a host port or DNS listener: the task must still be running and
// CNI CHECK must prove its live network namespace.
// Without those proofs the registry stays empty until an ordinary task start.
func (c *Client) rehydrateRunningMeshIngress(ctx context.Context, ctr containerd.Container, labels map[string]string) {
	c.rehydrateRunningMeshIngressAttempt(ctx, ctr, labels, 3)
}

func (c *Client) rehydrateRunningMeshIngressAttempt(ctx context.Context, ctr containerd.Container, labels map[string]string, retries int) {
	// Retry timers start with Background, so every entry must restore the
	// containerd namespace before loading or checking its inherited task.
	ctx = c.withNamespace(ctx)
	unlockNetwork := c.lockNetworkOperation(ctr.ID())
	defer unlockNetwork()
	// A delayed retry must honor a stop since the boot snapshot.
	if labels[labelKeyStoppedByUser] == "true" {
		return
	}
	scheduleRetry := func(reason string, cause error) {
		if retries <= 0 {
			c.logger.Error("wendy net ingress: exhausted inherited task recovery attempts",
				zap.String("container_id", ctr.ID()), zap.String("reason", reason), zap.Error(cause))
			return
		}
		c.logger.Warn("wendy net ingress: scheduling inherited task recheck",
			zap.String("container_id", ctr.ID()), zap.String("reason", reason), zap.Error(cause), zap.Int("retries_left", retries))
		go func() {
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-c.meshIngressStop:
				return
			}
			c.retryRunningMeshIngress(ctr, retries-1)
		}()
	}
	entitlements := networkWiringEntitlements(labels)
	if !needsGatewayDNS(labels[labelKeyIsolation], entitlements) {
		return
	}
	ent, meshTask := findMeshEntitlement(entitlements)
	if meshTask && c.meshIngress == nil {
		return
	}
	c.meshIngressMu.Lock()
	_, alreadyTracked := c.meshIngressRuns[ctr.ID()]
	c.meshIngressMu.Unlock()
	if alreadyTracked {
		return
	}
	appID := labels[labelKeyAppID]
	if appconfig.ValidateAppID(appID) != nil {
		return
	}
	task, err := ctr.Task(ctx, nil)
	if err != nil {
		return
	}
	status, err := task.Status(ctx)
	if err != nil || status.Status != containerd.Running || task.Pid() == 0 {
		return
	}
	pid := task.Pid()
	path := fmt.Sprintf("/proc/%d/ns/net", pid)
	before, err := os.Stat(path)
	if err != nil {
		return
	}
	result, err := readNetworkSandboxResult(ctr.ID())
	if err != nil {
		c.logger.Warn("no saved CNI result for running app; restart the app to restore its networking",
			zap.String("container_id", ctr.ID()), zap.Error(err))
		return
	}
	subnet, err := allocateSubnet(appID)
	if err != nil {
		return
	}
	ip, err := verifiedMeshResultIP(result, subnet)
	if err != nil {
		c.logger.Warn("wendy net ingress: inherited task failed network verification; ports remain denied",
			zap.String("container_id", ctr.ID()), zap.Error(err))
		return
	}
	if !networkNamespaceHasIP(path, ip) {
		c.logger.Warn("wendy net ingress: inherited task has no matching live network address; ports remain denied",
			zap.String("container_id", ctr.ID()), zap.String("ip", ip))
		return
	}
	checkResult, err := meshCheckResultForTask(result, networkSandboxPath(ctr.ID()), path)
	if err != nil {
		c.logger.Warn("wendy net ingress: inherited task has invalid CNI sandbox proof; ports remain denied",
			zap.String("container_id", ctr.ID()), zap.Error(err))
		return
	}
	if err := c.CNICheck(ctx, appID, ctr.ID(), path, checkResult, needsInternetDefaultRoute(entitlements)); err != nil {
		c.logger.Warn("wendy net ingress: inherited task failed CNI CHECK; ports remain denied",
			zap.String("container_id", ctr.ID()), zap.Error(err))
		return
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		return
	}
	status, err = task.Status(ctx)
	if err != nil || status.Status != containerd.Running || task.Pid() != pid {
		return
	}
	gateway, err := meshGateway(appID)
	if err != nil {
		return
	}
	if !c.ensureMeshDNS(ctr.ID(), gateway) {
		scheduleRetry("gateway DNS", fmt.Errorf("resolver unavailable on %s", gateway))
		return
	}
	keepDNS := false
	defer func() {
		if !keepDNS {
			c.releaseMeshDNS(ctr.ID(), appID)
		}
	}()
	if needsInternetDefaultRoute(entitlements) {
		if err := c.refreshInternetDNS(ctr.ID(), path, gateway); err != nil {
			scheduleRetry("internet DNS", err)
			return
		}
	}
	// The wait channel is required before publishing: without an exit watcher
	// a crash would leave the in-memory authorization alive indefinitely.
	waitCtx, cancelWait := context.WithCancel(c.withNamespace(context.Background()))
	exitCh, err := task.Wait(waitCtx)
	if err != nil {
		cancelWait()
		c.logger.Warn("wendy net ingress: cannot watch inherited task exit; ports remain denied",
			zap.String("container_id", ctr.ID()), zap.Error(err))
		return
	}
	run := c.beginMeshIngressRun(ctr.ID())
	watchExit := func() {
		defer cancelWait()
		select {
		case <-c.meshIngressStop:
		case exit, ok := <-exitCh:
			if ok && exit.Error() == nil {
				c.releaseExitedTaskNetwork(ctr.ID(), run)
			}
		}
	}
	if !meshTask {
		keepDNS = true
		go watchExit()
		return
	}
	if err := c.applyMeshIngressPorts(ctr.ID(), appID, path, ip, ent.Ports); err != nil {
		cancelWait()
		c.releaseMeshIngressRun(ctr.ID(), run)
		scheduleRetry("port setup", err)
		return
	}
	if err := hostnetwork.AddMeshUDPIntercept(ip, ent.ServiceCIDR, ctr.ID(), mesh.UDPProxyPort); err != nil {
		cancelWait()
		c.releaseMeshIngressRun(ctr.ID(), run)
		scheduleRetry("UDP interception", err)
		return
	}
	bridge, bridgeErr := net.InterfaceByName(bridgeName(appID))
	if bridgeErr != nil {
		cancelWait()
		c.releaseMeshIngressRun(ctr.ID(), run)
		scheduleRetry("app bridge", bridgeErr)
		return
	}
	if err := c.meshIngress.ClaimSource(ctr.ID(), appID, ip, ent.ServiceCIDR, bridge.Index); err != nil {
		cancelWait()
		c.releaseMeshIngressRun(ctr.ID(), run)
		scheduleRetry("source attribution", err)
		return
	}
	for _, pm := range ent.Ports {
		owned := c.meshIngress.OwnedBy(ctr.ID(), pm.Host)
		if pm.Protocol == "udp" {
			owned = c.meshIngress.OwnedUDPBy(ctr.ID(), pm.Host)
		}
		if owned {
			continue
		}
		// An iptables update may have lost xtables.lock to containerd or
		// another startup service. Keep the task denied and retry after the
		// contention subsides. Each retry rechecks the live task and CNI.
		cancelWait()
		c.releaseMeshIngressRun(ctr.ID(), run)
		scheduleRetry(fmt.Sprintf("port %d forward", pm.Host), meshingress.ErrPortDenied)
		return
	}
	status, err = task.Status(ctx)
	if err != nil || status.Status != containerd.Running || task.Pid() != pid {
		cancelWait()
		c.releaseMeshIngressRun(ctr.ID(), run)
		return
	}
	keepDNS = true
	go watchExit()
}

// SetStoppedByUser sets or clears the persisted stopped-by-user label on a
// single container (keyed by container ID). Used by the stop/start RPCs so a
// deliberate stop survives a reboot. A missing container is not an error — the
// caller may be operating on a best-effort set of IDs.
func (c *Client) SetStoppedByUser(ctx context.Context, containerID string, stopped bool) error {
	ctx = c.withNamespace(ctx)
	ctr, err := c.client.LoadContainer(ctx, containerID)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("loading container %q: %w", containerID, err)
	}
	return ctr.Update(ctx, func(ctx context.Context, client *containerd.Client, c *containers.Container) error {
		if c.Labels == nil {
			c.Labels = map[string]string{}
		}
		if stopped {
			c.Labels[labelKeyStoppedByUser] = "true"
		} else {
			delete(c.Labels, labelKeyStoppedByUser)
		}
		return nil
	})
}

// bootMigrationMarker records that the one-time stopped-by-user back-fill has
// run on this device. It lives under the persistent state dir so the migration
// runs exactly once over the device's lifetime, not once per boot.
const bootMigrationMarker = "/var/lib/wendy/boot-reconcile-migrated"

// MigrateStoppedByUserOnce back-fills the stopped-by-user mark for apps that
// predate it, so the upgrade to boot-reconcile doesn't resurrect apps the user
// had deliberately stopped. Apps stopped under an older agent carry no
// stopped-by-user label, so without this the first boot after upgrade would see
// them as eligible and start them.
//
// On its single run it marks every container that is NOT currently running as
// stopped-by-user; running apps (live tasks) are left unmarked so they keep
// coming back on future boots. This is only correct while the device is up —
// i.e. at agent upgrade (`wendy device update`), when stopped/running still
// reflect the user's intent — NOT after a reboot, when every task is dead. The
// persistent marker guarantees it runs once, on that upgrade. (Residual edge:
// if the device reboots after the binary is installed but before the agent ever
// runs, the first run is post-reboot and would mark everything; the normal
// update path restarts the agent immediately, so this is rare.)
func (c *Client) MigrateStoppedByUserOnce(ctx context.Context) error {
	if _, err := os.Stat(bootMigrationMarker); err == nil {
		return nil // already migrated
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat migration marker: %w", err)
	}

	ctx = c.withNamespace(ctx)
	ctrs, err := c.client.Containers(ctx, fmt.Sprintf("labels.%q", labelKeyAppVersion))
	if err != nil {
		return fmt.Errorf("listing containers: %w", err) // transient; retry, don't mark done
	}

	var marked int
	for _, ctr := range ctrs {
		if c.containerIsRunning(ctx, ctr) {
			continue // running now → keep eligible for boot reconcile
		}
		info, infoErr := ctr.Info(ctx)
		if infoErr != nil {
			c.logger.Warn("Boot migration: failed to read container info", zap.String("id", ctr.ID()), zap.Error(infoErr))
			continue
		}
		if info.Labels[labelKeyStoppedByUser] == "true" {
			continue // already marked
		}
		if err := c.SetStoppedByUser(ctx, ctr.ID(), true); err != nil {
			c.logger.Warn("Boot migration: failed to mark stopped-by-user", zap.String("id", ctr.ID()), zap.Error(err))
			continue
		}
		marked++
	}

	// Enumeration succeeded, so the snapshot is valid even if a few per-container
	// updates failed — mark done so we don't re-run (and re-snapshot post-reboot).
	if err := os.MkdirAll("/var/lib/wendy", 0o755); err != nil {
		return fmt.Errorf("creating state dir: %w", err)
	}
	if err := os.WriteFile(bootMigrationMarker, []byte("1\n"), 0o644); err != nil {
		return fmt.Errorf("writing migration marker: %w", err)
	}
	c.logger.Info("Boot reconcile migration complete", zap.Int("marked_stopped", marked), zap.Int("containers", len(ctrs)))
	return nil
}

// containerIsRunning reports whether the container currently has a running task.
func (c *Client) containerIsRunning(ctx context.Context, ctr containerd.Container) bool {
	task, err := ctr.Task(ctx, nil)
	if err != nil {
		return false
	}
	st, err := task.Status(ctx)
	return err == nil && st.Status == containerd.Running
}

func (c *Client) ListContainers(ctx context.Context) ([]*agentpb.AppContainer, error) {
	ctx = c.withNamespace(ctx)

	ctrs, err := c.client.Containers(ctx, fmt.Sprintf("labels.%q", labelKeyAppVersion))
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}

	type serviceEntry struct {
		name         string
		runningState agentpb.AppRunningState
	}
	type entry struct {
		version      string
		runningState agentpb.AppRunningState
		mcpPort      uint32
		httpPort     uint32
		services     []serviceEntry
		exitCode     int32
		exitReason   string // "" until an exit label is seen for this app
	}
	grouped := make(map[string]*entry)
	var order []string

	for _, ctr := range ctrs {
		// Containers already fetched these records for this enumeration. Keep
		// its metadata snapshot and still query each task's live status below.
		info, err := ctr.Info(ctx, containerd.WithoutRefreshedMetadata)
		if err != nil {
			c.logger.Warn("Failed to get container info", zap.String("id", ctr.ID()), zap.Error(err))
			continue
		}

		appVersion := info.Labels[labelKeyAppVersion]
		runningState := agentpb.AppRunningState_STOPPED
		if task, err := ctr.Task(ctx, nil); err == nil {
			if st, err := task.Status(ctx); err == nil && st.Status == containerd.Running {
				runningState = agentpb.AppRunningState_RUNNING
			}
		}

		var mcpPort uint32
		if portStr, ok := info.Labels[labelKeyMCPPort]; ok && portStr != "" {
			if p, err := strconv.ParseUint(portStr, 10, 32); err == nil {
				mcpPort = uint32(p)
			}
		}

		var httpPort uint32
		if portStr, ok := info.Labels[labelKeyHTTPPort]; ok && portStr != "" {
			if p, err := strconv.ParseUint(portStr, 10, 32); err == nil {
				httpPort = uint32(p)
			}
		}

		// labelKeyAppID is always set by wendyLabels; fall back to container ID
		// for containers created before this label was introduced.
		appID := info.Labels[labelKeyAppID]
		if appID == "" {
			appID = ctr.ID()
		}
		serviceName := info.Labels[labelKeyServiceName]

		svc := serviceEntry{name: serviceName, runningState: runningState}
		exitCode, exitReason, hasExit := parseExitLabels(info.Labels)
		// A container the user deliberately stopped isn't a crash to report,
		// even though its task exited (SIGTERM). The stopped-by-user mark wins.
		if info.Labels[labelKeyStoppedByUser] == "true" {
			hasExit = false
		}

		if e, ok := grouped[appID]; !ok {
			order = append(order, appID)
			ne := &entry{
				version:      appVersion,
				runningState: runningState,
				mcpPort:      mcpPort,
				httpPort:     httpPort,
				services:     []serviceEntry{svc},
			}
			if hasExit {
				ne.exitCode, ne.exitReason = exitCode, exitReason
			}
			grouped[appID] = ne
		} else {
			if runningState == agentpb.AppRunningState_RUNNING {
				e.runningState = agentpb.AppRunningState_RUNNING
			}
			if mcpPort != 0 && e.mcpPort == 0 {
				e.mcpPort = mcpPort
			}
			if httpPort != 0 && e.httpPort == 0 {
				e.httpPort = httpPort
			}
			// Keep the first exit reason seen for the app (multi-service apps
			// aggregate; a single stopped service's cause is better than none).
			if e.exitReason == "" && hasExit {
				e.exitCode, e.exitReason = exitCode, exitReason
			}
			e.services = append(e.services, svc)
		}
	}

	result := make([]*agentpb.AppContainer, 0, len(grouped))
	for _, appID := range order {
		e := grouped[appID]

		// Populate per-service entries for any app that declares named services
		// (single- or multi-service services-map apps). Single-container and
		// flattened single-service apps have an empty service name and leave
		// Services empty so callers can still distinguish them cheaply. Exposing
		// the per-service identity for single-service apps is what lets the
		// monitor reconcile them by their "{appID}_{serviceName}" container name
		// instead of restart-looping a healthy app (WDY-1552).
		var services []*agentpb.ServiceEntry
		hasNamedService := false
		for _, s := range e.services {
			if s.name != "" {
				hasNamedService = true
				break
			}
		}
		if hasNamedService {
			services = make([]*agentpb.ServiceEntry, len(e.services))
			for i, s := range e.services {
				services[i] = &agentpb.ServiceEntry{
					Name:         s.name,
					RunningState: s.runningState,
				}
			}
		}

		ac := &agentpb.AppContainer{
			AppName:      appID,
			AppVersion:   e.version,
			RunningState: e.runningState,
			McpPort:      e.mcpPort,
			HttpPort:     e.httpPort,
			Services:     services,
		}
		// Exit diagnostics are only meaningful for a stopped app; a running app
		// may carry stale labels from a prior run, so don't surface them.
		if e.runningState == agentpb.AppRunningState_STOPPED && e.exitReason != "" {
			ac.ExitCode = e.exitCode
			ac.TerminationReason = e.exitReason
		}
		result = append(result, ac)
	}
	return result, nil
}

// AppDeclaredVolumes maps every Wendy-managed app (bare appID) to the
// persistent volume names its containers declare via persist entitlement
// labels. Names are sanitized the same way applyPersist sanitizes them before
// creating the host directory, so they match the directory names under
// /var/lib/wendy/volumes. Multi-service apps are grouped under their appID
// with the union of all services' declarations.
//
// This is the source of truth for volume ownership: volumes are shared across
// apps by name, so a name may appear under several apps. Containers deployed
// before entitlement labels existed carry no persist labels and contribute
// nothing — callers must treat an app that is absent from the map as
// "ownership unknown", not "owns nothing", and fail safe.
func (c *Client) AppDeclaredVolumes(ctx context.Context) (map[string][]string, error) {
	ctx = c.withNamespace(ctx)

	ctrs, err := c.client.Containers(ctx, fmt.Sprintf("labels.%q", labelKeyAppVersion))
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}

	declared := make(map[string]map[string]bool)
	for _, ctr := range ctrs {
		info, err := ctr.Info(ctx)
		if err != nil {
			// Propagate rather than skip: a container we cannot inspect might
			// declare a volume another app is about to delete, and callers rely
			// on a complete map to protect shared volumes.
			return nil, fmt.Errorf("getting container info for %q: %w", ctr.ID(), err)
		}
		appID := info.Labels[labelKeyAppID]
		if appID == "" {
			appID = ctr.ID()
		}
		for _, ent := range parseEntitlementsFromAnnotations(info.Labels) {
			if ent.Type != appconfig.EntitlementPersist {
				continue
			}
			name := filepath.Base(ent.Name)
			if name == "." || name == ".." || name == "/" || name == "" {
				continue
			}
			if declared[appID] == nil {
				declared[appID] = make(map[string]bool)
			}
			declared[appID][name] = true
		}
	}

	out := make(map[string][]string, len(declared))
	for app, names := range declared {
		list := make([]string, 0, len(names))
		for n := range names {
			list = append(list, n)
		}
		sort.Strings(list)
		out[app] = list
	}
	return out, nil
}

func (c *Client) GetContainerMCPPort(ctx context.Context, appName string) (uint32, error) {
	ctx = c.withNamespace(ctx)
	ctr, err := c.client.LoadContainer(ctx, appName)
	if err != nil {
		return 0, fmt.Errorf("loading container %q: %w", appName, err)
	}
	info, err := ctr.Info(ctx)
	if err != nil {
		return 0, fmt.Errorf("getting container info for %q: %w", appName, err)
	}
	portStr, ok := info.Labels[labelKeyMCPPort]
	if !ok || portStr == "" {
		return 0, nil
	}
	p, err := strconv.ParseUint(portStr, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("parsing mcp port label for %q: %w", appName, err)
	}
	return uint32(p), nil
}

func (c *Client) GetContainerRestartPolicyLabel(ctx context.Context, appName string) (string, error) {
	ctx = c.withNamespace(ctx)
	ctr, err := c.client.LoadContainer(ctx, appName)
	if err != nil {
		return "", fmt.Errorf("loading container %q: %w", appName, err)
	}
	info, err := ctr.Info(ctx)
	if err != nil {
		return "", fmt.Errorf("getting container info for %q: %w", appName, err)
	}
	return info.Labels[labelKeyRestartPolicy], nil
}

// GetContainerStats collects memory and image-size stats for all Wendy-managed containers.
// Memory is read from cgroup metrics (only available for running tasks). Storage is the
// image size from the content store. Both values are 0 if unavailable.
func (c *Client) GetContainerStats(ctx context.Context) ([]*agentpb.ContainerStats, error) {
	ctx = c.withNamespace(ctx)

	containers, err := c.client.Containers(ctx, fmt.Sprintf("labels.%q", labelKeyAppVersion))
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}

	var result []*agentpb.ContainerStats
	for _, ctr := range containers {
		appName := ctr.ID()
		stat := &agentpb.ContainerStats{AppName: appName}

		// Storage: image size from content store.
		if img, imgErr := ctr.Image(ctx); imgErr == nil {
			if sz, szErr := img.Size(ctx); szErr == nil {
				stat.StorageBytes = sz
			}
		}

		// Memory: cgroup metrics from running task.
		if task, taskErr := ctr.Task(ctx, nil); taskErr == nil {
			if metric, metErr := task.Metrics(ctx); metErr == nil {
				stat.MemoryBytes = extractMemoryBytes(metric)
			}
		}

		result = append(result, stat)
	}
	return result, nil
}

// cpuUsageNanos returns cumulative user+sys CPU nanoseconds, clamped at 0.
func cpuUsageNanos(m services.ContainerMetrics) uint64 {
	total := m.UserCPUNanos + m.SysCPUNanos
	if total < 0 {
		return 0
	}
	return uint64(total)
}

// GetResourceStats returns cumulative per-container CPU nanoseconds and current
// memory usage, keyed by container ID (matching GetContainerStats). The client
// computes CPU percentages from deltas between consecutive samples.
func (c *Client) GetResourceStats(ctx context.Context) ([]*agentpb.ResourceContainerStats, error) {
	ctx = c.withNamespace(ctx)

	containers, err := c.client.Containers(ctx, fmt.Sprintf("labels.%q", labelKeyAppVersion))
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}

	var result []*agentpb.ResourceContainerStats
	for _, ctr := range containers {
		stat := &agentpb.ResourceContainerStats{AppName: ctr.ID()}
		if task, taskErr := ctr.Task(ctx, nil); taskErr == nil {
			if metric, metErr := task.Metrics(ctx); metErr == nil {
				m := extractContainerMetrics(metric)
				stat.CpuUsageNanos = cpuUsageNanos(m)
				stat.MemoryBytes = m.MemBytes
			}
		}
		result = append(result, stat)
	}
	return result, nil
}

func (c *Client) GetContainerMetrics(ctx context.Context, appName string) (services.ContainerMetrics, error) {
	ctx = c.withNamespace(ctx)
	container, err := c.client.LoadContainer(ctx, appName)
	if err != nil {
		return services.ContainerMetrics{}, err
	}
	task, err := container.Task(ctx, nil)
	if err != nil {
		return services.ContainerMetrics{}, err
	}
	metric, err := task.Metrics(ctx)
	if err != nil {
		return services.ContainerMetrics{}, err
	}
	return extractContainerMetrics(metric), nil
}

// extractContainerMetrics decodes cgroup v1 or v2 task metrics into a ContainerMetrics snapshot.
func extractContainerMetrics(metric *types.Metric) services.ContainerMetrics {
	switch {
	case typeurl.Is(metric.Data, (*cgroupv1.Metrics)(nil)):
		m := &cgroupv1.Metrics{}
		if err := typeurl.UnmarshalTo(metric.Data, m); err != nil {
			return services.ContainerMetrics{}
		}
		var result services.ContainerMetrics
		if m.CPU != nil && m.CPU.Usage != nil {
			result.UserCPUNanos = int64(m.CPU.Usage.User)
			result.SysCPUNanos = int64(m.CPU.Usage.Kernel)
		}
		if m.Memory != nil && m.Memory.Usage != nil {
			result.MemBytes = int64(m.Memory.Usage.Usage)
		}
		return result
	case typeurl.Is(metric.Data, (*cgroupv2.Metrics)(nil)):
		m := &cgroupv2.Metrics{}
		if err := typeurl.UnmarshalTo(metric.Data, m); err != nil {
			return services.ContainerMetrics{}
		}
		var result services.ContainerMetrics
		if m.CPU != nil {
			result.UserCPUNanos = int64(m.CPU.UserUsec) * 1000
			result.SysCPUNanos = int64(m.CPU.SystemUsec) * 1000
		}
		if m.Memory != nil {
			result.MemBytes = int64(m.Memory.Usage)
		}
		return result
	}
	return services.ContainerMetrics{}
}

// extractMemoryBytes decodes cgroup v1 or v2 task metrics and returns memory usage in bytes.
func extractMemoryBytes(metric *types.Metric) int64 {
	return extractContainerMetrics(metric).MemBytes
}

func streamReader(r io.Reader, ch chan<- services.ContainerOutput, buildOutput func([]byte) services.ContainerOutput) {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			data := make([]byte, n)
			copy(data, buf[:n])
			ch <- buildOutput(data)
		}
		if err != nil {
			return
		}
	}
}

// hasBluetooth returns true if the app config includes a bluetooth entitlement.
func hasAvahiEntitlement(entitlements []appconfig.Entitlement) bool {
	for _, ent := range entitlements {
		if ent.Type == appconfig.EntitlementAvahi {
			return true
		}
	}
	return false
}

func hasAvahi(cfg *appconfig.AppConfig) bool {
	for _, ent := range cfg.Entitlements {
		if ent.Type == appconfig.EntitlementAvahi {
			return true
		}
	}
	return false
}

// requireAvahi enforces fail-closed startup for the avahi entitlement: a
// container that declares it may only start when the avahi bridge binaries
// are present, mirroring the bluetooth/proxy invariant (WDY-1093).
func requireAvahi(cfg *appconfig.AppConfig, containerName string) error {
	if hasAvahi(cfg) && !avahibridge.IsAvailable() {
		return fmt.Errorf("cannot start container %q: the avahi entitlement requires avahi-daemon, dbus-daemon, xdg-dbus-proxy and nsenter, which are not all available on this device", containerName)
	}
	return nil
}

func hasBluetooth(cfg *appconfig.AppConfig) bool {
	for _, ent := range cfg.Entitlements {
		if ent.Type == appconfig.EntitlementBluetooth {
			return true
		}
	}
	return false
}

// startAvahiForTask launches the per-container avahi-daemon inside the task
// network namespace before the entrypoint is released. The address check
// asserts the completed CNI setup so the daemon never starts address-less.
func (c *Client) startAvahiForTask(ctx context.Context, containerName string, pid uint32) error {
	if pid == 0 {
		return fmt.Errorf("no task PID for avahi netns")
	}
	netns, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", pid))
	if err != nil {
		return fmt.Errorf("anchoring avahi task namespace: %w", err)
	}
	defer netns.Close()
	nsPath := fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), netns.Fd())
	// Check the actual namespace, not the app's group-isolation label:
	// single-service bridge apps also have a private namespace, while a host
	// network entitlement can remove one even with isolation="isolated".
	if err := validateAvahiNamespace(nsPath, "/proc/self/ns/net"); err != nil {
		return err
	}
	addrOK := func(ctx context.Context) (bool, error) {
		out, err := exec.CommandContext(ctx, "nsenter", "--net="+nsPath,
			"ip", "-o", "-4", "addr", "show", "up").CombinedOutput()
		if err != nil {
			return false, fmt.Errorf("checking task network namespace: %w: %s", err, strings.TrimSpace(string(out)))
		}
		for _, line := range strings.Split(string(out), "\n") {
			f := strings.Fields(line)
			if len(f) >= 4 && f[2] == "inet" && !strings.HasPrefix(f[3], "127.") {
				return true, nil
			}
		}
		return false, nil
	}
	return c.avahiManager.StartDaemon(ctx, containerName, nsPath, addrOK)
}

func validateAvahiNamespace(taskPath, hostPath string) error {
	taskNS, err := os.Stat(taskPath)
	if err != nil {
		return fmt.Errorf("avahi task network namespace: %w", err)
	}
	hostNS, err := os.Stat(hostPath)
	if err != nil {
		return fmt.Errorf("avahi host network namespace: %w", err)
	}
	if os.SameFile(taskNS, hostNS) {
		return fmt.Errorf("avahi requires a private network namespace")
	}
	return nil
}

// requireDBusProxy enforces the D-Bus sandboxing invariant for WDY-1093: a
// container that declares the bluetooth (D-Bus) entitlement may only start when
// xdg-dbus-proxy is available to scope D-Bus to org.bluez. When the proxy
// manager is absent, starting the container would silently break bluetooth (or,
// in older builds, grant unfiltered system-bus access), so refuse loudly
// instead of degrading silently. Returns nil when it is safe to proceed.
func (c *Client) requireDBusProxy(cfg *appconfig.AppConfig, containerName string) error {
	if hasBluetooth(cfg) && c.proxyManager == nil {
		return fmt.Errorf("cannot start container %q: the bluetooth entitlement requires xdg-dbus-proxy to filter D-Bus access, which is not available on this device", containerName)
	}
	return nil
}

func ensureDataSockets(provider AppDataSocketProvider, appID, service string, entitlements []appconfig.Entitlement) (string, error) {
	grant, err := appconfig.RecordingAudioGrant(appID, service, entitlements)
	if err != nil {
		return "", err
	}
	if grant != nil {
		p, ok := provider.(interface {
			EnsureRecordingAudio(string, string, []appconfig.Entitlement) (string, error)
		})
		if !ok {
			return "", fmt.Errorf("agent does not support recording-audio")
		}
		return p.EnsureRecordingAudio(appID, service, entitlements)
	}
	streams := appconfig.RecordingStreams(entitlements)
	if len(streams) == 0 {
		return provider.Ensure(appID, service)
	}
	p, ok := provider.(interface {
		EnsureStreams(string, string, map[string]appconfig.RecordingStream) (string, error)
	})
	if !ok {
		return "", fmt.Errorf("agent does not support recording streams")
	}
	return p.EnsureStreams(appID, service, streams)
}

// entitlementRoleError refuses, on a Closed device, the entitlements the
// caller's role must not grant. Admin and recording-audio need an operator
// key and build needs the owner. Open and Enrolled devices carry no role
// and are not checked.
func entitlementRoleError(ctx context.Context, cfg *appconfig.AppConfig) error {
	role, closed := trustedkeys.CallerRole(ctx)
	if !closed {
		return nil
	}
	if name, min, denied := deniedEntitlement(role, cfg); denied {
		return fmt.Errorf("the %s entitlement needs the %s key and this deploy has %s; remove it from wendy.json or deploy with the %s key", name, min, describeRole(role), min)
	}
	return nil
}

// deniedEntitlement returns the first entitlement in cfg that role must not
// grant, and the role it needs.
func deniedEntitlement(role trustedkeys.Role, cfg *appconfig.AppConfig) (string, trustedkeys.Role, bool) {
	for _, e := range []struct {
		name string
		min  trustedkeys.Role
	}{
		{appconfig.EntitlementAdmin, trustedkeys.RoleOperator},
		{appconfig.EntitlementRecordingAudio, trustedkeys.RoleOperator},
		{appconfig.EntitlementBuild, trustedkeys.RoleOwner},
	} {
		if role < e.min && cfg.HasEntitlement(e.name) {
			return e.name, e.min, true
		}
	}
	return "", trustedkeys.RoleNone, false
}

// ImageReplaceError refuses, on a Closed device, pointing imageName at new
// content while an app made from it holds an entitlement the caller's role
// could not deploy: the app's next restart would run the new image with that
// entitlement. Open and Enrolled devices are not checked. imageName is
// normalized first, because containers record the normalized name.
func ImageReplaceError(ctx context.Context, client containerLister, imageName string) error {
	if _, closed := trustedkeys.CallerRole(ctx); !closed {
		return nil
	}
	imageName = normalizeImageName(imageName)
	ctrs, err := client.Containers(ctx, fmt.Sprintf("image==%q", imageName))
	if err != nil {
		return fmt.Errorf("finding the apps made from %s: %w", imageName, err)
	}
	return imageReplaceError(ctx, ctrs)
}

// containerLister is the part of *containerd.Client ImageReplaceError uses.
type containerLister interface {
	Containers(ctx context.Context, filters ...string) ([]containerd.Container, error)
}

func imageReplaceError(ctx context.Context, ctrs []containerd.Container) error {
	role, _ := trustedkeys.CallerRole(ctx)
	for _, ctr := range ctrs {
		labels, err := ctr.Labels(ctx)
		if err != nil {
			return fmt.Errorf("reading the app's entitlements: %w", err)
		}
		if name, min, denied := deniedEntitlement(role, &appconfig.AppConfig{Entitlements: parseEntitlementsFromAnnotations(labels)}); denied {
			return status.Errorf(codes.PermissionDenied, "app %s has the %s entitlement, so only the %s key can update it; ask the device owner to deploy it, or use another app name", labels[labelKeyAppID], name, min)
		}
	}
	return nil
}

func describeRole(r trustedkeys.Role) string {
	if r == trustedkeys.RoleNone {
		return "no key"
	}
	return "the " + r.String() + " role"
}
