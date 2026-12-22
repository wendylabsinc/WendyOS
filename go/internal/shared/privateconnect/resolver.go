// Package privateconnect resolves private device aliases against live LAN,
// signed mesh and Cloud inventory within a single authenticated tenant.
package privateconnect

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudtransport"
	"github.com/wendylabsinc/wendy/go/internal/shared/lanprobe"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/clockskew"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudunenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollflow"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshname"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/privatealias"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const discoveryTimeout = 3 * time.Second
const lanHeadStart = 500 * time.Millisecond
const meshDiscoveryTimeout = 15 * time.Second
const meshProbeTimeout = 15 * time.Second

// Resolver binds one host's discovery and transport drivers. Connect does not
// consult CLI flags or change login. The zero value uses the saved profile
// and noninteractive transports. Custom drivers must honor cancellation and
// support concurrent reads. An agent returned to the caller owns its transport.
type Resolver struct {
	ReadMesh   func(context.Context) (sessionbroker.OperatorDirectory, error)
	BrowseLAN  func(context.Context) ([]models.LANDevice, error)
	FetchCloud func(context.Context, *config.AuthConfig, bool) ([]*cloudpbv2.Asset, error)
	Prepare    func(context.Context, *config.AuthConfig) error

	ConnectMesh  func(context.Context, string) (*agentroute.Selection, error)
	ConnectCloud func(context.Context, *config.AuthConfig, *cloudpbv2.Asset) (*grpcclient.AgentConnection, error)
	Dialer       *agentdial.Dialer
	EnforcePin   func(key, address string, conn *grpcclient.AgentConnection) error

	Offline func(*config.AuthConfig, *cloudpbv2.Asset, string) error
}

// defaults installs the same live data sources for apps and the CLI.
// Passing a custom source changes neither selection nor authentication policy.
func (r *Resolver) defaults() {
	if r.Dialer == nil {
		r.Dialer = agentdial.New()
	}
	if r.EnforcePin == nil {
		r.EnforcePin = agentdial.EnforcePinAt
	}
	if r.ConnectCloud == nil {
		r.ConnectCloud = func(ctx context.Context, auth *config.AuthConfig, asset *cloudpbv2.Asset) (*grpcclient.AgentConnection, error) {
			return cloudtransport.ConnectAssetV2(ctx, auth, asset, os.Getenv("WENDY_BROKER_URL"))
		}
	}
	if r.ReadMesh == nil {
		r.ReadMesh = sessionbroker.ReadOperatorDirectoryAutomatic
	}
	if r.ConnectMesh == nil {
		r.ConnectMesh = meshconnect.Target
	}
	if r.BrowseLAN == nil {
		r.BrowseLAN = BrowseLAN
	}
	if r.FetchCloud == nil {
		r.FetchCloud = (accountops.Services{Refresh: cloudaccess.EnsureCloudAccessToken}).Assets
	}
	if r.Prepare == nil {
		r.Prepare = cloudaccess.PrepareDefaultCloudCertificate
	}
}

func pinIdentity(cfg *config.Config, key string) (*certs.WendyIdentity, bool) {
	pin, ok := cfg.DevicePinFor(key)
	if !ok {
		return nil, false
	}
	return enrollflow.ExpectedIdentityForPin(pin), true
}

func expectedIdentity(a privatealias.Alias, cfg *config.Config, tenant meshid.Tenant) (*certs.WendyIdentity, error) {
	if identity, found := pinIdentity(cfg, a.PinKey(tenant)); found {
		if identity == nil || identity.EntityType != certs.EntityAsset || identity.TenantUUID != tenant.String() {
			return nil, agentdial.RefuseIdentity("private device alias %q has an invalid saved binding for the selected organization", a.Host)
		}
		return identity, nil
	}
	// An older full alias can seed the scoped pin. A bare name can also
	// come from ordinary LAN discovery and has no Cloud-name provenance.
	identity, _ := pinIdentity(cfg, a.Host)
	if identity != nil && identity.EntityType == certs.EntityAsset && identity.TenantUUID == tenant.String() {
		return identity, nil
	}
	return nil, nil
}

// BrowseLAN retains confirmed sightings until the entire conflict window expires.
func BrowseLAN(ctx context.Context) ([]models.LANDevice, error) {
	return browseLAN(ctx, discovery.CollectLANUntilTimeout)
}

func browseLAN(ctx context.Context, collect func(context.Context, discovery.StreamOptions, time.Duration) ([]models.LANDevice, error)) ([]models.LANDevice, error) {
	// Keep the entire browse window: the normal picker collector can settle on
	// the local agent before a delayed peer or conflicting name responds. The
	// collector also returns confirmed sightings on a budget-expired shutdown.
	var backendErr error
	devices, err := collect(ctx, discovery.StreamOptions{
		OnBackendError: func(err error) { backendErr = err },
	}, discoveryTimeout)
	if backendErr != nil {
		return devices, backendErr
	}
	if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		return nil, err
	}
	return devices, nil
}

type sightings struct {
	mesh     sessionbroker.OperatorDirectory
	lan      []models.LANDevice
	cloud    []*cloudpbv2.Asset
	meshErr  error
	lanErr   error
	cloudErr error
}

func (s sightings) failure(err error) error {
	for _, item := range []struct {
		source string
		err    error
	}{{"Wendy Net", s.meshErr}, {"LAN discovery", s.lanErr}, {"Cloud inventory", s.cloudErr}} {
		if item.err != nil {
			err = errors.Join(err, fmt.Errorf("%s: %w", item.source, item.err))
		}
	}
	return err
}

func (r Resolver) gather(ctx context.Context, alias privatealias.Alias, tenant meshid.Tenant, expected *certs.WendyIdentity, auth *config.AuthConfig) (sightings, *agentroute.Selection, error) {
	ctx, cancel := context.WithCancel(ctx)
	var work sync.WaitGroup
	defer func() {
		cancel()
		work.Wait()
	}()
	var sources sightings
	type meshResult struct {
		directory sessionbroker.OperatorDirectory
		err       error
	}
	type lanResult struct {
		rows []models.LANDevice
		err  error
	}
	type cloudResult struct {
		assets []*cloudpbv2.Asset
		err    error
	}
	mesh := make(chan meshResult, 1)
	lan := make(chan lanResult, 1)
	cloud := make(chan cloudResult, 1)
	work.Add(1)
	go func(out chan<- meshResult) {
		defer work.Done()
		bounded, stop := context.WithTimeout(ctx, meshDiscoveryTimeout)
		defer stop()
		result, err := r.ReadMesh(bounded)
		out <- meshResult{result, err}
	}(mesh)
	startLAN := func(out chan<- lanResult, budget time.Duration) {
		work.Go(func() {
			bounded, stop := context.WithTimeout(ctx, budget)
			defer stop()
			rows, err := r.BrowseLAN(bounded)
			out <- lanResult{rows, err}
		})
	}
	lanBudget := discoveryTimeout
	if alias.UUID != "" {
		lanBudget = lanHeadStart
	}
	startLAN(lan, lanBudget)
	cloudAuth := *auth
	cloudAuth.Certificates = slices.Clone(auth.Certificates)
	work.Add(1)
	go func(out chan<- cloudResult) {
		defer work.Done()
		bounded, stop := context.WithTimeout(ctx, discoveryTimeout)
		defer stop()
		if err := r.Prepare(bounded, &cloudAuth); err != nil {
			out <- cloudResult{err: err}
			return
		}
		if len(cloudAuth.Certificates) == 0 || cloudAuth.Certificates[0].TenantUUID() != tenant.String() {
			out <- cloudResult{err: errors.New("selected organization changed during private alias discovery")}
			return
		}
		assets, err := r.FetchCloud(bounded, &cloudAuth, false)
		out <- cloudResult{assets, err}
	}(cloud)

	headStart := time.NewTimer(lanHeadStart)
	defer headStart.Stop()
	grace := headStart.C
	nameWindow := time.NewTimer(discoveryTimeout)
	defer nameWindow.Stop()
	nameDeadline := nameWindow.C
	extendedLAN := false
	var lanFailure error
	for {
		select {
		case <-ctx.Done():
			return sources, nil, ctx.Err()
		case <-grace:
			grace = nil
		case <-nameDeadline:
			nameDeadline = nil
		case result := <-mesh:
			mesh = nil
			sources.mesh, sources.meshErr = result.directory, result.err
		case result := <-lan:
			lan = nil
			sources.lan, sources.lanErr = result.rows, result.err
		case result := <-cloud:
			cloud = nil
			sources.cloud, sources.cloudErr = result.assets, result.err
			if len(cloudAuth.Certificates) != 0 && cloudAuth.Certificates[0].TenantUUID() == tenant.String() {
				*auth = cloudAuth
			}
		}
		if err := ctx.Err(); err != nil {
			return sources, nil, err
		}
		candidate, selectionErr := choose(alias, tenant, expected, sources, time.Now())
		if alias.UUID != "" && selectionErr == nil && len(candidate.lan) != 0 {
			selected, err := r.connectLAN(ctx, alias, auth, candidate)
			if !unreachable(err) {
				return sources, selected, err
			}
			lanFailure, sources.lan = err, nil
		}
		// Inventory includes offline assets. Only a Cloud presence hint can
		// end discovery early while a cold Wendy Net join is still pending.
		cloudReady := candidate.cloud.GetLastHeartbeat() != nil
		// Process the initial browse even when its result and the grace
		// timer become ready together.
		if alias.UUID != "" && grace == nil && (lan == nil || extendedLAN) && selectionErr == nil && (candidate.mesh != "" || cloudReady) {
			return sources, nil, nil
		}
		if alias.UUID == "" && lan == nil && cloud == nil &&
			(mesh == nil || nameDeadline == nil && selectionErr == nil && (len(candidate.lan) != 0 || cloudReady)) {
			return sources, nil, nil
		}
		if lan == nil && alias.UUID != "" && !extendedLAN && lanFailure == nil && sources.lanErr == nil {
			extendedLAN = true
			lan = make(chan lanResult, 1)
			startLAN(lan, discoveryTimeout-lanHeadStart)
		}
		if mesh == nil && lan == nil && cloud == nil {
			return sources, nil, lanFailure
		}
	}
}

type route struct {
	device  meshid.Device
	trusted bool
	mesh    string
	lan     []models.LANDevice
	cloud   *cloudpbv2.Asset
}

// LAN names are hints, never identity authority. A friendly alias needs a saved
// binding, a signed mesh name, or authenticated Cloud inventory. Explicit UUID
// aliases already supply the expected device within the selected tenant.
func choose(alias privatealias.Alias, tenant meshid.Tenant, expected *certs.WendyIdentity, sources sightings, now time.Time) (route, error) {
	candidates := make(map[meshid.Device]*route)
	expectedUUID := alias.UUID
	if expected != nil {
		expectedUUID = expected.EntityID
	}
	matches := func(name string, device meshid.Device) bool {
		if expectedUUID != "" && device.UUID().String() == expectedUUID {
			return true
		}
		if alias.UUID != "" {
			return false
		}
		label, valid := meshname.ShortDeviceLabel(name)
		return valid && label == alias.Label
	}
	add := func(device meshid.Device, trusted bool) *route {
		candidate := candidates[device]
		if candidate == nil {
			candidate = &route{device: device}
			candidates[device] = candidate
		}
		candidate.trusted = candidate.trusted || trusted
		return candidate
	}
	if expectedUUID != "" {
		device, err := meshid.ParseDevice(tenant, expectedUUID)
		if err != nil {
			return route{}, err
		}
		add(device, true)
	}
	snapshot := sources.mesh
	if snapshot.State == "ready" && snapshot.Captured <= now.Add(time.Second).UnixMilli() && now.UnixMilli()-snapshot.Captured <= 10000 {
		// A bounded directory may omit another device with the same name. Its
		// visible rows still route an explicit UUID, but cannot exclude friendly
		// name collisions, even when Cloud or a saved binding agrees with a row.
		if snapshot.Truncated && alias.UUID == "" {
			return route{}, fmt.Errorf("private device alias %q cannot be resolved safely from an incomplete mesh directory; use device-<uuid>.wendy.internal or a canonical mesh/Cloud selector", alias.Host)
		}
		for _, row := range snapshot.Devices {
			device, err := meshid.DeviceFromPrincipal(row.Principal)
			if err != nil || device.Tenant() != tenant || row.Device != device.UUID().String() || row.Tenant != tenant.String() || clockskew.Passed(time.UnixMilli(row.Expires), now) || row.Selector != sessionbroker.MeshSelector(device) || !matches(row.Name, device) {
				continue
			}
			add(device, true).mesh = row.Selector
		}
	}
	for _, asset := range sources.cloud {
		if asset == nil || asset.GetOrganizationId() != tenant.String() {
			continue
		}
		if _, err := meshid.ParseDeviceUUID(asset.GetId()); err != nil {
			continue
		}
		// The Cloud routing ID need not equal the enrolled device ID.
		device, err := meshid.ParseDevice(tenant, cloudunenroll.DeviceID(asset))
		if err != nil || device.Tenant() != tenant || !matches(asset.GetName(), device) {
			continue
		}
		candidate := add(device, true)
		if candidate.cloud != nil && candidate.cloud.GetId() != asset.GetId() {
			return route{}, fmt.Errorf("private device alias %q has conflicting Cloud asset bindings", alias.Host)
		}
		candidate.cloud = asset
	}
	for _, row := range sources.lan {
		device, err := meshid.DeviceFromPrincipal(row.PrincipalURI)
		if err != nil || device.Tenant() != tenant {
			continue
		}
		candidate := candidates[device]
		if candidate == nil {
			if !matches(row.CloudName, device) {
				continue
			}
			candidate = add(device, alias.UUID != "")
		}
		candidate.lan = append(candidate.lan, row)
	}
	if len(candidates) > 1 {
		if expected != nil {
			for _, candidate := range candidates {
				if candidate.trusted && candidate.device.UUID().String() != expectedUUID {
					return route{}, agentdial.RefuseIdentity("private device alias %q now points to a different device; verify the device UUID and use 'wendy device unpin %s' before reconnecting", alias.Host, alias.Host)
				}
			}
		}
		return route{}, fmt.Errorf("private device alias %q is ambiguous; use its device UUID or canonical mesh/Cloud selector", alias.Host)
	}
	for _, candidate := range candidates {
		if !candidate.trusted {
			return route{}, fmt.Errorf("cannot authenticate friendly private alias %q from LAN discovery alone: %w; try the same hostname when Cloud inventory is reachable, or use device-<uuid>.wendy.internal", alias.Host, certs.ErrExpectedDeviceIdentity)
		}
		return *candidate, nil
	}
	return route{}, fmt.Errorf("private device alias %q was not found in the selected organization", alias.Host)
}

// Connect selects a private alias using the saved account and noninteractive
// transports. The caller owns the returned route, including any live agent.
func Connect(ctx context.Context, value string) (*agentroute.Selection, bool, error) {
	return Resolver{}.Connect(ctx, value)
}

// Connect reports matched even on failure so a private name is never retried
// as an ordinary hostname. A successful selection must be closed by the caller.
func (r Resolver) Connect(ctx context.Context, value string) (*agentroute.Selection, bool, error) {
	alias, matched, err := privatealias.Parse(value)
	if !matched || err != nil {
		return nil, matched, err
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	r.defaults()
	cfg, err := config.Load()
	if err != nil {
		return nil, true, err
	}
	auth, tenant, err := alias.AuthScope(cfg, func(format string, args ...any) error { return agentdial.RefuseIdentity(format, args...) })
	if err != nil {
		return nil, true, err
	}
	pinKey := alias.PinKey(tenant)
	expected, err := expectedIdentity(alias, cfg, tenant)
	if err != nil {
		return nil, true, err
	}
	if alias.UUID != "" && expected != nil && expected.EntityID != alias.UUID {
		return nil, true, agentdial.RefuseIdentity("private device alias %q does not match its saved device binding", alias.Host)
	}
	sources, selected, err := r.gather(ctx, alias, tenant, expected, auth)
	if selected != nil {
		return selected, true, nil
	}
	if err != nil {
		return nil, true, sources.failure(err)
	}
	candidate, err := choose(alias, tenant, expected, sources, time.Now())
	if err != nil {
		return nil, true, sources.failure(err)
	}
	if len(candidate.lan) > 0 {
		selected, err := r.connectLAN(ctx, alias, auth, candidate)
		if err == nil || !unreachable(err) || (candidate.mesh == "" && candidate.cloud == nil) {
			return selected, true, err
		}
	}
	if candidate.mesh != "" {
		if err := candidate.checkTunnel(ctx, auth); err != nil {
			return nil, true, err
		}
		selected, err := r.ConnectMesh(ctx, candidate.mesh)
		if err == nil && (selected == nil || (selected.Agent == nil) == (selected.Lite == nil)) {
			selected.Close()
			return nil, true, errors.New("invalid mesh route for private alias")
		}
		if err == nil && selected.Agent != nil {
			err = probeAgent(ctx, selected.Agent, meshProbeTimeout)
			if err != nil {
				selected.Close()
			}
		}
		if err == nil {
			if selected.Agent != nil {
				if err := r.EnforcePin(pinKey, selected.Agent.Addr, selected.Agent); err != nil {
					selected.Close()
					return nil, true, err
				}
				selected.PinKey, selected.Agent.DevicePinKey = pinKey, pinKey
			}
			return selected, true, nil
		}
		// Discovery can precede a local router loss. Only the broker's typed
		// readiness failures permit another path to the same selected identity;
		// authentication, policy and unclassified transport failures stay terminal.
		recoverable, _ := sessionbroker.OperatorRecovery(err)
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		if !recoverable || candidate.cloud == nil {
			return nil, true, err
		}
	}
	if candidate.cloud != nil {
		if err := r.Prepare(ctx, auth); err != nil {
			return nil, true, err
		}
		if len(auth.Certificates) == 0 || auth.Certificates[0].TenantUUID() != tenant.String() {
			return nil, true, fmt.Errorf("selected organization changed during private alias connection")
		}
		if err := candidate.checkTunnel(ctx, auth); err != nil {
			return nil, true, err
		}
		selector := cloudsession.Selector{Endpoint: auth.CloudGRPC, TenantUUID: tenant.String(), AssetUUID: candidate.cloud.GetId()}.String()
		if accountops.IsLite(candidate.cloud) {
			selected, err := agentroute.CloudLite(auth, candidate.cloud, selector)
			return selected, true, err
		}
		conn, err := r.ConnectCloud(ctx, auth, candidate.cloud)
		if err != nil {
			return nil, true, r.cloudConnectError(ctx, auth, selector, candidate.cloud, err)
		}
		if err := probeAgent(ctx, conn, cloudrelay.ConnectionSetupTimeout); err != nil {
			if conn != nil {
				conn.Close()
			}
			return nil, true, r.cloudConnectError(ctx, auth, selector, candidate.cloud, fmt.Errorf("authenticating the device through Cloud: %w", err))
		}
		if err := r.EnforcePin(pinKey, conn.Addr, conn); err != nil {
			conn.Close()
			return nil, true, err
		}
		conn.DevicePinKey = pinKey
		return &agentroute.Selection{Agent: conn, Selector: selector, PinKey: pinKey}, true, nil
	}
	return nil, true, sources.failure(fmt.Errorf("private device alias %q identifies %s but no reachable LAN, mesh or Cloud endpoint was found", alias.Host, candidate.device.Principal()))
}

// Cloud inventory already confirmed enrollment. Ask for the online view
// after a transport-level refusal so an authentication failure keeps its
// own status, and an available device keeps its original transport error.
func (r Resolver) cloudConnectError(ctx context.Context, auth *config.AuthConfig, selector string, asset *cloudpbv2.Asset, err error) error {
	if status.Code(err) != codes.Unavailable {
		return err
	}
	bounded, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	online, lookupErr := r.FetchCloud(bounded, auth, true)
	if lookupErr != nil || slices.ContainsFunc(online, func(a *cloudpbv2.Asset) bool { return a.GetId() == asset.GetId() }) {
		return err
	}
	if r.Offline == nil {
		return failure.Wrap(status.Errorf(codes.Unavailable, "cloud asset %s is offline", asset.GetId()), failure.NetworkUnavailable, failure.Retry)
	}
	target, _, parseErr := cloudsession.ParseSelector(selector)
	if parseErr != nil {
		return err
	}
	return r.Offline(auth, asset, config.OrganizationLabel(target.Endpoint, target.TenantUUID))
}

// Cloud creates a lazy TLS client, while a mesh proxy verifies the selected
// peer when it first forwards an RPC. Probe before pinning either connection.
func probeAgent(ctx context.Context, conn *grpcclient.AgentConnection, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if conn == nil {
		return errors.New("missing connection for private alias")
	}
	if _, cached := conn.CachedAgentVersion(); cached {
		return nil
	}
	probe, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	version, err := conn.AgentService.GetAgentVersion(probe, &agentpb.GetAgentVersionRequest{})
	if err == nil {
		conn.CacheAgentVersion(version)
	}
	return err
}

func (r Resolver) connectLAN(ctx context.Context, alias privatealias.Alias, auth *config.AuthConfig, candidate route) (*agentroute.Selection, error) {
	addresses := r.addresses(ctx, candidate.lan)
	if len(addresses) == 0 {
		return nil, &agentdial.NoAuthenticatedEndpointError{Msg: "private alias has no LAN agent address"}
	}
	pinKey := alias.PinKey(candidate.device.Tenant())
	dial := func(ctx context.Context) (*grpcclient.AgentConnection, error) {
		credentials := *auth
		credentials.Certificates = slices.Clone(auth.Certificates)
		if err := r.Prepare(ctx, &credentials); err != nil {
			return nil, err
		}
		if len(credentials.Certificates) == 0 || credentials.Certificates[0].TenantUUID() != candidate.device.Tenant().String() {
			return nil, fmt.Errorf("selected organization changed during private alias connection")
		}
		if err := candidate.checkTunnel(ctx, &credentials); err != nil {
			return nil, err
		}
		identity := candidate.identity()
		target := r.Dialer.NewTargetCandidates(pinKey, addresses)
		if err := target.Err(); err != nil {
			return nil, err
		}
		if target.Expected != nil && !target.Expected.SameEntity(identity) {
			return nil, agentdial.RefuseIdentity("private device alias %q changed identity", alias.Host)
		}
		target.Expected = &identity
		conn, _, err := r.Dialer.DialWithCerts(ctx, target, credentials.Certificates)
		if err != nil {
			return nil, err
		}
		if conn == nil || !conn.IsMTLS {
			if conn != nil {
				conn.Close()
			}
			return nil, certs.ErrExpectedDeviceIdentity
		}
		if err := r.EnforcePin(pinKey, addresses[0], conn); err != nil {
			conn.Close()
			return nil, err
		}
		conn.Host, conn.DevicePinKey = alias.Host, pinKey
		return conn, nil
	}
	conn, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	conn.Reconnect = dial
	return &agentroute.Selection{Agent: conn, Selector: pinKey, PinKey: pinKey}, nil
}

// Only a silent endpoint permits fallback. Evidence of a different or
// unauthenticated peer remains terminal even when another route is live.
func unreachable(err error) bool {
	var failure *agentdial.NoAuthenticatedEndpointError
	return errors.As(err, &failure) && !failure.CertSeen && failure.Diagnostic == nil
}

func (c route) identity() certs.WendyIdentity {
	return certs.WendyIdentity{TenantUUID: c.device.Tenant().String(), EntityType: certs.EntityAsset, EntityID: c.device.UUID().String(), Principal: c.device.Principal()}
}

func (c route) checkTunnel(ctx context.Context, auth *config.AuthConfig) error {
	if err := cloudaccess.RequireAppTunnelOperator(ctx, auth); err != nil {
		return err
	}
	return cloudaccess.RequireAppTunnelDevice(ctx, c.identity())
}

func (r Resolver) addresses(ctx context.Context, rows []models.LANDevice) []string {
	var addresses []string
	seen := map[string]bool{}
	for _, row := range rows {
		for _, addr := range lanprobe.DialCandidates(ctx, r.Dialer, row) {
			if !seen[addr] && len(addresses) < agentdial.MaxDialCandidates {
				seen[addr] = true
				addresses = append(addresses, addr)
			}
		}
	}
	return addresses
}
