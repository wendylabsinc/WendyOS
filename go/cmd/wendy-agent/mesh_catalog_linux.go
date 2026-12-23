//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/mesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshcatalog"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshingress"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"go.uber.org/zap"
)

type catalogApp struct {
	name, appID, ip, bridge, netnsPath, gateway string
	namespace                                   *os.File
	hostPorts                                   *hostPorts
	standing                                    []func()
	discovery                                   appconfig.ServiceDiscoveryPolicy
}

type catalogBridgeRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type catalogMesh struct {
	ctx      context.Context
	cancel   context.CancelFunc
	catalog  *meshcatalog.Catalog
	snapshot func() localmesh.NodeSnapshot
}

type catalogEnrollment struct {
	suspended bool
	identity  context.Context
	ctx       context.Context
	cancel    context.CancelFunc
	device    meshid.Device
	vips      *mesh.VIPTable
	bridges   map[string]catalogBridgeRun
	retryDone chan struct{}
}

type meshCatalogManager struct {
	lifecycle  sync.Mutex
	mu         sync.Mutex
	enrollment *catalogEnrollment
	local      *catalogEnrollment
	host       *meshcatalog.LANBrowser
	mesh       *catalogMesh
	cloud      *meshcatalog.CloudCatalogue
	ingress    *meshingress.Registry
	logger     *zap.Logger
	apps       map[string]catalogApp
	lanReady   bool
	localOnly  bool
}

func newMeshCatalogManager(_ string, ingress *meshingress.Registry, logger *zap.Logger) *meshCatalogManager {
	return &meshCatalogManager{ingress: ingress, logger: logger, apps: map[string]catalogApp{}, lanReady: true,
		cloud: meshcatalog.NewCloudCatalogue(), host: meshcatalog.NewLANBrowser(true, true),
		local: &catalogEnrollment{ctx: context.Background(), bridges: make(map[string]catalogBridgeRun)},
	}
}

func (m *meshCatalogManager) CloudCatalogue() *meshcatalog.CloudCatalogue { return m.cloud }

func (m *meshCatalogManager) runtimeLocked() *catalogEnrollment {
	if m.enrollment != nil {
		return m.enrollment
	}
	return m.local
}

// runHostBrowser is replaced in tests.
var runHostBrowser = func(ctx context.Context, b *meshcatalog.LANBrowser) error { return b.Run(ctx) }

// SetLocalOnly applies the "local" network-access choice; call it before
// apps start.
func (m *meshCatalogManager) SetLocalOnly() {
	m.mu.Lock()
	m.localOnly = true
	m.mu.Unlock()
}

func (m *meshCatalogManager) RunHostDiscovery(ctx context.Context) {
	go m.retryBridges(ctx, m.local)
	m.mu.Lock()
	localOnly := m.localOnly
	m.mu.Unlock()
	if localOnly {
		// Local access keeps the agent off the LAN, mDNS included.
		<-ctx.Done()
		return
	}
	for ctx.Err() == nil {
		if err := runHostBrowser(ctx, m.host); err != nil && ctx.Err() == nil {
			m.logger.Warn("host DNS-SD stopped", zap.Error(err))
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
}

func (m *meshCatalogManager) Enroll(ctx context.Context, credentials *localmesh.Credentials, vips *mesh.VIPTable) {
	if credentials == nil || vips == nil {
		return
	}
	m.lifecycle.Lock()
	defer m.lifecycle.Unlock()
	m.mu.Lock()
	if m.enrollment != nil {
		m.mu.Unlock()
		return
	}
	m.local.suspended = true
	bridges := m.local.bridges
	m.local.bridges = make(map[string]catalogBridgeRun)
	m.mu.Unlock()
	stopCatalogBridges(bridges)

	m.mu.Lock()
	appCtx, cancel := context.WithCancel(ctx)
	e := &catalogEnrollment{identity: ctx, ctx: appCtx, cancel: cancel, device: credentials.Device, vips: vips,
		bridges: make(map[string]catalogBridgeRun), retryDone: make(chan struct{})}
	m.enrollment = e
	m.startBridgesLocked(e)
	m.mu.Unlock()
	go func() { defer close(e.retryDone); m.retryBridges(e.ctx, e) }()
}

func stopCatalogBridges(bridges map[string]catalogBridgeRun) {
	for _, bridge := range bridges {
		bridge.cancel()
	}
	for _, bridge := range bridges {
		<-bridge.done
	}
}

func (m *meshCatalogManager) startBridgesLocked(e *catalogEnrollment) {
	for _, app := range m.apps {
		if err := m.startBridge(e, app); err != nil {
			m.logger.Warn("app mDNS bridge unavailable", zap.String("app_id", app.appID), zap.Error(err))
		}
	}
}

func (m *meshCatalogManager) Unenroll(ctx context.Context) {
	m.lifecycle.Lock()
	defer m.lifecycle.Unlock()
	m.mu.Lock()
	e := m.enrollment
	if e == nil || e.identity != ctx {
		m.mu.Unlock()
		return
	}
	m.enrollment = nil
	m.mu.Unlock()
	e.cancel()
	stopCatalogBridges(e.bridges)
	<-e.retryDone

	m.mu.Lock()
	m.local.suspended = false
	m.startBridgesLocked(m.local)
	m.mu.Unlock()
}

func (m *meshCatalogManager) DisablePhysicalLANProjection() {
	m.mu.Lock()
	m.lanReady = false
	m.mu.Unlock()
}

func (m *meshCatalogManager) Activate(ctx context.Context, credentials *localmesh.Credentials, snapshot func() localmesh.NodeSnapshot, _ *mesh.VIPTable, ethernet, wifi bool, hub *localmesh.ControlHub) error {
	if hub == nil {
		return errors.New("wendy net catalog requires a running node")
	}
	return m.attachMesh(ctx, credentials, snapshot, ethernet, wifi, hub.ReplaceServices)
}

func (m *meshCatalogManager) attachMesh(ctx context.Context, credentials *localmesh.Credentials, snapshot func() localmesh.NodeSnapshot, _, _ bool, replace func([]localmesh.ManifestService) error) error {
	if credentials == nil || snapshot == nil || replace == nil {
		return errors.New("wendy net catalog requires a running node")
	}
	authorize := func(appID, serviceType string, hostPort uint16) error {
		allowed := m.ingress.AllowedApp(appID, hostPort)
		if strings.HasSuffix(serviceType, "._udp") {
			allowed = m.ingress.AllowedUDPApp(appID, hostPort)
		}
		if !allowed {
			return meshingress.ErrPortDenied
		}
		return nil
	}
	catalog, err := meshcatalog.NewManifestCatalog("default", credentials.Device, authorize, replace, snapshot)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.enrollment == nil || m.enrollment.ctx.Err() != nil || m.enrollment.device != credentials.Device || ctx.Err() != nil {
		return errors.New("wendy net catalog requires active enrollment")
	}
	if m.mesh != nil {
		return errors.New("wendy net catalog already active")
	}
	activeCtx, cancel := context.WithCancel(ctx)
	active := &catalogMesh{ctx: activeCtx, cancel: cancel, catalog: catalog, snapshot: snapshot}
	m.mesh = active
	return nil
}

// retryBridges recovers from an unavailable CNI bridge and a socket failure.
func (m *meshCatalogManager) retryBridges(ctx context.Context, e *catalogEnrollment) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		m.mu.Lock()
		if m.runtimeLocked() != e || e.suspended {
			m.mu.Unlock()
			continue
		}
		for _, app := range m.apps {
			if run, exists := e.bridges[app.name]; exists {
				select {
				case <-run.done:
					delete(e.bridges, app.name)
				default:
					continue
				}
			}
			if err := m.startBridge(e, app); err != nil {
				m.logger.Debug("app mDNS bridge retry failed", zap.String("app_id", app.appID), zap.Error(err))
			}
		}
		m.mu.Unlock()
	}
}

func (m *meshCatalogManager) Deactivate() {
	m.mu.Lock()
	active := m.mesh
	m.mesh = nil
	m.mu.Unlock()
	if active != nil {
		active.cancel()
	}
}

// meshLocked returns only a live catalogue belonging to this enrollment.
func (m *meshCatalogManager) meshLocked(e *catalogEnrollment) *catalogMesh {
	if m.enrollment != e || e == nil || e.ctx.Err() != nil || m.mesh == nil || m.mesh.ctx.Err() != nil {
		return nil
	}
	return m.mesh
}

// GatewayOffers returns the verified signed gateway offers this mesh sees,
// and SetGatewayOffer publishes or withdraws this host's own offer. The
// sharing controller drives both through the node adapter.
func (m *meshCatalogManager) GatewayOffers() []meshcatalog.Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	if active := m.meshLocked(m.enrollment); active != nil {
		return active.catalog.GatewayOffers(time.Now())
	}
	return nil
}

func (m *meshCatalogManager) SetGatewayOffer(enable bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	active := m.meshLocked(m.enrollment)
	if active == nil {
		// The old catalogue and its signed offers are already detached. A
		// pending sharing cleanup must be able to finish after node shutdown;
		// otherwise it prevents every subsequent carrier activation.
		if !enable {
			return nil
		}
		return errors.New("wendy net catalog is not active")
	}
	if enable {
		_, err := active.catalog.PublishGatewayOffer(time.Now())
		return err
	}
	_, err := active.catalog.WithdrawGatewayOffer(time.Now())
	return err
}

func (m *meshCatalogManager) StartMeshApp(containerName, appID, ip, bridge, netnsPath, gateway string, ports []appconfig.PortMapping, discovery appconfig.ServiceDiscoveryPolicy) error {
	address := net.ParseIP(ip)
	if containerName == "" || appID == "" || address == nil || address.To4() == nil || bridge == "" || netnsPath == "" || net.ParseIP(gateway) == nil {
		return errors.New("invalid wendy net app network for mDNS")
	}
	m.lifecycle.Lock()
	defer m.lifecycle.Unlock()
	m.stopMeshApp(containerName)
	m.mu.Lock()
	listeners := &hostPorts{loopbackOnly: m.localOnly}
	m.mu.Unlock()
	var standing []func()
	for _, port := range ports {
		if port.Scope()&appconfig.DiscoveryHost == 0 {
			continue
		}
		protocol := port.Protocol
		if protocol == "" {
			protocol = "tcp"
		}
		close, _, err := listeners.acquire(protocol, port.BindAddress, port.Host, ip, port.Container)
		if err != nil {
			for _, release := range standing {
				release()
			}
			return err
		}
		standing = append(standing, close)
	}

	// Pin the task namespace before retaining it for delayed LAN discovery.
	// A PID path can name an unrelated task after the original task exits.
	namespace, err := os.Open(netnsPath)
	if err != nil {
		for _, release := range standing {
			release()
		}
		return fmt.Errorf("pin wendy net app namespace: %w", err)
	}
	pinnedPath := fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), namespace.Fd())
	app := catalogApp{namespace: namespace, name: containerName, appID: appID, ip: ip, bridge: bridge, netnsPath: pinnedPath, gateway: gateway, hostPorts: listeners, standing: standing, discovery: discovery}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.apps[containerName] = app
	m.cloud.SetApp(containerName, discovery)
	var hostTypes []string
	for _, rule := range discovery.Browse {
		if rule.Scope()&appconfig.DiscoveryHost != 0 {
			hostTypes = append(hostTypes, rule.Service)
		}
	}
	m.host.Browse(containerName, hostTypes)
	if err := m.startBridge(m.runtimeLocked(), app); err != nil {
		m.logger.Warn("app mDNS bridge unavailable", zap.String("app_id", appID), zap.Error(err))
	}
	return nil
}

func (m *meshCatalogManager) StopMeshApp(containerName string) {
	m.lifecycle.Lock()
	defer m.lifecycle.Unlock()
	m.stopMeshApp(containerName)
}

func (m *meshCatalogManager) stopMeshApp(containerName string) {
	m.mu.Lock()
	app := m.apps[containerName]
	delete(m.apps, containerName)
	e := m.runtimeLocked()
	bridge := e.bridges[containerName]
	delete(e.bridges, containerName)
	m.mu.Unlock()
	if bridge.cancel != nil {
		bridge.cancel()
		<-bridge.done
	}
	for _, close := range app.standing {
		close()
	}
	m.cloud.RemoveApp(containerName)
	m.host.Browse(containerName, nil)
	if app.namespace != nil {
		_ = app.namespace.Close()
	}
}

// startBridge is called under m.mu. A bridge binds only its app's CNI bridge
// and accepts announcements only from that app's container IP.
func (m *meshCatalogManager) startBridge(e *catalogEnrollment, app catalogApp) error {
	if !app.discovery.HasScope(appconfig.DiscoveryHost) && (!e.device.IsValid() || !app.discovery.HasScope(appconfig.DiscoveryPeers)) {
		return nil
	}
	iface, err := net.InterfaceByName(app.bridge)
	if err != nil {
		return err
	}
	scope := meshcatalog.AppScope{AppID: app.appID, AppIP: net.ParseIP(app.ip), BridgeIndex: iface.Index}
	publisher := &catalogAppPublications{manager: m, enrollment: e, app: app, claims: map[publicationKey]catalogPortClaim{}}
	scope.ResolvePort = func(serviceType string, containerPort, _ uint16) uint16 {
		for _, target := range []appconfig.DiscoveryScope{appconfig.DiscoveryHost, appconfig.DiscoveryWendyNet, appconfig.DiscoveryCloud} {
			if _, _, allowed := app.discovery.Publication(serviceType, containerPort, target); allowed {
				return containerPort
			}
		}
		return 0
	}
	scope.Publish, scope.Refresh, scope.Withdraw = publisher.publish, publisher.refresh, publisher.withdraw
	policy := func(network appconfig.DiscoveryScope) meshcatalog.BrowsePolicy {
		return func(_ string, record meshcatalog.Record) bool {
			device, err := meshid.DeviceFromPrincipal(record.Key.Device)
			return err == nil && device.Tenant() == e.device.Tenant() && record.Key.Mesh == "default" &&
				(device != e.device || record.Key.AppID != app.appID) && app.discovery.BrowseAllowed(record.Type, network)
		}
	}
	bridge, err := meshcatalog.NewMDNSBridge(scope, e.vips, policy(appconfig.DiscoveryWendyNet), func(meshcatalog.Record) {})
	if err != nil {
		return err
	}
	bridge.SetMeshProjection(func() (*meshcatalog.Catalog, localmesh.NodeSnapshot) {
		m.mu.Lock()
		active := m.meshLocked(e)
		m.mu.Unlock()
		if active == nil {
			return nil, localmesh.NodeSnapshot{}
		}
		return active.catalog, active.snapshot()
	})
	bridge.SetCloudProjection(m.cloud.Snapshot, policy(appconfig.DiscoveryCloud))
	bridge.SetPublicationRefresh(publisher.generatedRefresh())
	closeProjection := func() {}
	if m.lanReady {
		project, closeVIPs, err := meshcatalog.NewLANVIPProjector(app.netnsPath, func(err error) {
			m.logger.Debug("host service projection unavailable", zap.Error(err))
		})
		if err != nil {
			return err
		}
		closeProjection = closeVIPs
		bridge.SetHostProjection(func(now time.Time) []meshcatalog.LANService {
			return filterLANServices(m.host.Snapshot(now), app.discovery)
		}, project)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan struct{})
	e.bridges[app.name] = catalogBridgeRun{cancel, done}
	go func() {
		defer close(done)
		defer publisher.close()
		defer closeProjection()
		if err := bridge.Run(ctx); err != nil && ctx.Err() == nil {
			m.logger.Warn("app mDNS bridge stopped", zap.String("app_id", app.appID), zap.Error(err))
		}
	}()
	return nil
}

func filterLANServices(services []meshcatalog.LANService, policy appconfig.ServiceDiscoveryPolicy) []meshcatalog.LANService {
	var allowed []meshcatalog.LANService
	for _, service := range services {
		for _, rr := range service.Records {
			if ptr, ok := rr.(*dns.PTR); ok {
				typ := strings.TrimSuffix(strings.ToLower(ptr.Hdr.Name), ".local.")
				if policy.BrowseAllowed(typ, appconfig.DiscoveryHost) {
					allowed = append(allowed, service)
					break
				}
			}
		}
	}
	return allowed
}

// SensorSources projects only live authenticated native SensorLink endpoints.
func (m *meshCatalogManager) SensorSources() []models.LANDevice {
	m.mu.Lock()
	active := m.meshLocked(m.enrollment)
	m.mu.Unlock()
	if active == nil {
		return nil
	}
	return meshSensorSources(active.snapshot())
}
