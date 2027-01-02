package pairing

import (
	"context"
	"errors"
	"fmt"
	"github.com/wendylabsinc/wendy/go/camera"
	"github.com/wendylabsinc/wendy/go/hardware"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Policy struct {
	DiscoverLocal func(context.Context) ([]models.DiscoveredDevice, error)
	OrgIDs        func() (map[int32]bool, error)
	TenantIDs     func() (map[string]bool, error)
}

func Configured() Policy {
	return Policy{DiscoverLocal: DiscoverLocal, OrgIDs: OrgIDs, TenantIDs: TenantIDs}
}
func orgLabel(endpoint string, id int32) string {
	return config.OrganizationLabel(endpoint, strconv.FormatInt(int64(id), 10))
}
func userFacingGRPCError(err error) string { return status.Convert(err).Message() }
func DiscoverLocal(ctx context.Context) ([]models.DiscoveredDevice, error) {
	lan, err := discovery.DiscoverSensorSources(ctx, 0, nil)
	if err != nil {
		return nil, fmt.Errorf("discovering devices: %w", err)
	}
	return (&models.DevicesCollection{LANDevices: lan}).MergedDevices(), nil
}
func Sources(sources []*agentpbv2.DiscoveredSensorSource) []models.DiscoveredDevice {
	lan := make([]models.LANDevice, 0, len(sources))
	for _, s := range sources {
		if s == nil {
			continue
		}
		d := models.LANDevice{
			ID:            s.GetId(),
			DisplayName:   s.GetDisplayName(),
			Hostname:      s.GetHostname(),
			IPAddress:     s.GetIpAddress(),
			Addresses:     s.GetAddresses(),
			Port:          int(s.GetPort()),
			IsMTLS:        s.GetIsMtls(),
			Caps:          s.GetCaps(),
			WendyLite:     s.GetWendyLite(),
			InterfaceType: string(models.InterfaceLAN),
			IsWendyDevice: true,
		}
		d.Sensorlink = slices.Contains(d.Caps, "sensors")
		if s.GetAssetId() > 0 {
			d.AssetID = s.GetAssetId()
		}
		if s.GetOrgId() > 0 {
			d.OrgID = s.GetOrgId()
		}
		d.TenantUUID = discovery.CanonicalTenantUUID(s.GetTenantUuid())
		if d.TenantUUID != "" && discovery.DevicePrincipalInTenant(s.GetPrincipalUri(), d.TenantUUID) {
			d.PrincipalURI = s.GetPrincipalUri()
		}
		lan = append(lan, d)
	}
	return (&models.DevicesCollection{LANDevices: lan}).MergedDevices()
}
func TenantIDs() (map[string]bool, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	tenants := make(map[string]bool)
	for _, auth := range cfg.Auth {
		for _, cert := range auth.Certificates {
			if tenant := cert.TenantUUID(); tenant != "" {
				tenants[tenant] = true
			}
		}
	}
	if len(tenants) == 0 {
		return nil, config.ErrNotLoggedIn
	}
	return tenants, nil
}
func OrgIDs() (map[int32]bool, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("loading config: %w", err)
	}
	orgs := make(map[int32]bool)
	for i := range cfg.Auth {
		for _, c := range cfg.Auth[i].Certificates {
			if c.OrganizationID > 0 {
				orgs[int32(c.OrganizationID)] = true
			}
		}
	}
	if len(orgs) == 0 {
		return nil, config.ErrNotLoggedIn
	}
	return orgs, nil
}
func OrgAllowed(cliOrgs map[int32]bool, sourceOrg int32) error {
	if cliOrgs[sourceOrg] {
		return nil
	}
	have := make([]int, 0, len(cliOrgs))
	for org := range cliOrgs {
		have = append(have, int(org))
	}
	sort.Ints(have)
	labels := make([]string, len(have))
	for i, org := range have {
		labels[i] = orgLabel("", int32(org))
	}
	yours := "no organizations"
	if len(labels) == 1 {
		yours = "organization " + labels[0]
	} else if len(labels) > 1 {
		yours = "organizations " + strings.Join(labels, ", ")
	}
	return fmt.Errorf("device is in organization %s, but you are logged in to %s; pairing is only allowed within an organization you belong to", orgLabel("", sourceOrg), yours)
}
func Source(d models.DiscoveredDevice) hardware.SensorSource {
	return hardware.SensorSource{AssetID: d.AssetID, OrgID: d.OrgID, Principal: sensorSourcePrincipal(d), Name: d.DisplayName, Lite: d.WendyLite, MTLS: d.IsMTLS, SensorCapable: slices.Contains(d.Caps, "sensors")}
}
func pairingName(name string, source *models.DiscoveredDevice) string {
	if name != "" {
		return name
	}
	return source.DisplayName
}
func cleanRPCError(err error) error {
	switch status.Code(err) {
	case codes.Unavailable:
		return fmt.Errorf("device is not reachable")
	case codes.PermissionDenied:
		return fmt.Errorf("not authorized to pair with this device")
	default:
		return fmt.Errorf("sensor pairing request failed: %s", userFacingGRPCError(err))
	}
}

type sensorPairScanMsg struct {
	devices []models.DiscoveredDevice
	// localNetwork means devices came from this computer's network because the
	// device's agent cannot scan its own.
	localNetwork     bool
	pairings         []*agentpbv2.SensorPairing
	discoveryErr     error
	pairingsErr      error
	principalPairing bool
}

type sensorPairHandler struct {
	ctx    context.Context
	client agentpbv2.WendySensorPairingServiceClient
	// discoverLocal scans this computer's network. It runs only when the
	// device's agent predates DiscoverSensorSources.
	discoverLocal func(context.Context) ([]models.DiscoveredDevice, error)
	orgIDs        func() (map[int32]bool, error)
	tenantIDs     func() (map[string]bool, error)
	name          string
	sensors       []string
}

// load reads the device's saved pairings and the sensor sources on its
// network. The SensorLink tab and the scripted operations both start here.
func (h *sensorPairHandler) load(ctx context.Context) sensorPairScanMsg {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	resp, err := h.client.ListSensorPairings(ctx, &agentpbv2.ListSensorPairingsRequest{})
	msg := sensorPairScanMsg{}
	if err != nil {
		msg.pairingsErr = cleanRPCError(err)
	} else {
		msg.pairings = resp.GetPairings()
		msg.principalPairing = resp.GetSupportsPrincipalPairing()
	}
	msg.devices, msg.localNetwork, msg.discoveryErr = h.discoverSources(ctx)
	if msg.discoveryErr == nil {
		msg.discoveryErr = ctx.Err()
	}
	return msg
}

// ErrDiscoveryUnsupported is discoverSources' answer for an agent that
// predates DiscoverSensorSources when no local fallback is configured, as for
// scripted pairing.
var ErrDiscoveryUnsupported = errors.New("this device's Wendy Agent cannot scan its network for sensor sources; update it")

// discoverSources asks the device which sensor sources it sees on its own
// network, since that is where its agent looks for the source after pairing.
// Only an agent that predates DiscoverSensorSources (UNIMPLEMENTED) falls back
// to this computer's network, and localNetwork reports that. Any other failure
// is returned rather than replaced by a local scan, whose sources the device
// may be unable to reach.
func (h *sensorPairHandler) discoverSources(ctx context.Context) (devices []models.DiscoveredDevice, localNetwork bool, err error) {
	resp, err := h.client.DiscoverSensorSources(ctx, &agentpbv2.DiscoverSensorSourcesRequest{})
	if status.Code(err) == codes.Unimplemented {
		if h.discoverLocal == nil {
			return nil, false, ErrDiscoveryUnsupported
		}
		devices, err = h.discoverLocal(ctx)
		return devices, true, err
	}
	if err != nil {
		return nil, false, sensorDiscoveryError(ctx, err)
	}
	return Sources(resp.GetSources()), false, nil
}

// sensorDiscoveryError maps a DiscoverSensorSources call that failed under ctx
// to text for the SensorLink tab, which prefixes it with "Discovery failed: ".
func sensorDiscoveryError(ctx context.Context, err error) error {
	switch status.Code(err) {
	case codes.Unavailable, codes.PermissionDenied:
		return cleanRPCError(err)
	case codes.DeadlineExceeded:
		if ctx.Err() != nil {
			// The tab's own deadline, which ListSensorPairings spends from
			// too, ran out: the call may never have reached the device.
			return errors.New("the device did not answer in time")
		}
		return errors.New("the device did not finish scanning its network in time")
	}
	return fmt.Errorf("the device could not scan its network: %s", userFacingGRPCError(err))
}

// add pairs the device with source once the source's organization or tenant
// is one the CLI is signed in to.
func (h *sensorPairHandler) add(ctx context.Context, source models.DiscoveredDevice) (*agentpbv2.SensorPairing, error) {
	principal := sensorSourcePrincipal(source)
	var err error
	if principal != "" {
		if h.tenantIDs == nil {
			err = fmt.Errorf("sign in to the sensor's organization before pairing")
		} else {
			var tenants map[string]bool
			tenants, err = h.tenantIDs()
			if err == nil && !tenants[source.TenantUUID] {
				err = fmt.Errorf("sign in to the sensor's organization before pairing")
			}
		}
	} else {
		var orgs map[int32]bool
		if h.orgIDs == nil {
			return nil, config.ErrNotLoggedIn
		}
		orgs, err = h.orgIDs()
		if err == nil {
			err = OrgAllowed(orgs, source.OrgID)
		}
	}
	if err != nil {
		return nil, err
	}
	target := Source(source)
	target.Name = pairingName(h.name, &source)
	pairing, err := hardware.PairSensor(ctx, h.client, target, h.sensors)
	if err != nil {
		return nil, cleanRPCError(err)
	}
	return pairing, nil
}

func (h *sensorPairHandler) remove(ctx context.Context, assetID int32, principal string) error {
	if err := hardware.ForgetSensor(ctx, h.client, assetID, principal); err != nil {
		return cleanRPCError(err)
	}
	return nil
}

type sensorPairRow struct {
	assetID   int32
	principal string
	name      string
	source    *models.DiscoveredDevice
	pairing   *agentpbv2.SensorPairing
}

// Merge by asset identity, retaining saved pairings even when their sources
// are offline. Those rows must remain available to the forget action.
func sensorPairRows(devices []models.DiscoveredDevice, pairings []*agentpbv2.SensorPairing) []sensorPairRow {
	byID := make(map[string]sensorPairRow)
	for i := range devices {
		d := &devices[i]
		if d.Sensorlink && sensorSourcePairable(*d) {
			principal := sensorSourcePrincipal(*d)
			byID[sensorPairKey(d.AssetID, principal)] = sensorPairRow{assetID: d.AssetID, principal: principal, name: d.DisplayName, source: d}
		}
	}
	for _, p := range pairings {
		if p == nil {
			continue
		}
		key := sensorPairKey(p.SourceAssetId, p.SourcePrincipalUri)
		row := byID[key]
		row.assetID, row.principal, row.pairing = p.SourceAssetId, p.SourcePrincipalUri, p
		if p.Name != "" {
			row.name = p.Name
		}
		byID[key] = row
	}
	rows := make([]sensorPairRow, 0, len(byID))
	for _, row := range byID {
		if row.name == "" {
			row.name = sensorPairLabel(row.assetID, row.principal)
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if (rows[i].pairing != nil) != (rows[j].pairing != nil) {
			return rows[i].pairing != nil
		}
		if rows[i].name != rows[j].name {
			return rows[i].name < rows[j].name
		}
		return sensorPairKey(rows[i].assetID, rows[i].principal) < sensorPairKey(rows[j].assetID, rows[j].principal)
	})
	return rows
}

func sensorSourcePairable(d models.DiscoveredDevice) bool {
	return d.AssetID > 0 || (d.IsMTLS && sensorSourcePrincipal(d) != "")
}
func sensorSourcePrincipal(d models.DiscoveredDevice) string {
	if d.AssetID > 0 {
		return ""
	}
	return d.PrincipalURI
}
func sensorPairKey(assetID int32, principal string) string {
	if principal != "" {
		return principal
	}
	return fmt.Sprintf("asset:%d", assetID)
}
func sensorPairLabel(assetID int32, principal string) string {
	if principal != "" {
		if id, err := certs.ParsePrincipal(principal); err == nil {
			return id.EntityID
		}
		return principal
	}
	return fmt.Sprintf("Asset %d", assetID)
}

// Rows exposes the same identity merge used for interactive and scripted pairing.
type Row struct {
	AssetID         int32
	Principal, Name string
	Source          *models.DiscoveredDevice
	Pairing         *agentpbv2.SensorPairing
}

func Rows(devices []models.DiscoveredDevice, pairs []*agentpbv2.SensorPairing) []Row {
	rows := sensorPairRows(devices, pairs)
	out := make([]Row, len(rows))
	for i, r := range rows {
		out[i] = Row{r.assetID, r.principal, r.name, r.source, r.pairing}
	}
	return out
}
func preflight(ctx context.Context, conn *grpcclient.AgentConnection) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	v, ok := conn.CachedAgentVersion()
	if !ok && conn.AgentService != nil {
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		v, _ = conn.AgentService.GetAgentVersion(probe, &pb.GetAgentVersionRequest{})
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if strings.EqualFold(v.GetOs(), "darwin") && slices.Contains(v.GetFeatureset(), "native-process") {
		return errors.New("network camera management is not supported by Wendy Agent for macOS")
	}
	return nil
}
func (policy Policy) sensorHandler(ctx context.Context, conn *grpcclient.AgentConnection) *sensorPairHandler {
	return &sensorPairHandler{ctx: ctx, client: conn.SensorPairingService,
		discoverLocal: policy.DiscoverLocal, orgIDs: policy.OrgIDs, tenantIDs: policy.TenantIDs}
}

func (policy Policy) Sensors(ctx context.Context, conn *grpcclient.AgentConnection) (hardware.Pairings, error) {
	msg := policy.sensorHandler(ctx, conn).load(ctx)
	if msg.pairingsErr != nil {
		return hardware.Pairings{}, msg.pairingsErr
	}
	out := hardware.Pairings{}
	if msg.localNetwork {
		out.Warning = "This Agent is too old to scan its network. These discoveries are from this Mac; update the Agent for remote discovery."
	}
	if msg.discoveryErr != nil {
		out.Warning = "Could not discover sources: " + msg.discoveryErr.Error()
	}
	for _, row := range sensorPairRows(msg.devices, msg.pairings) {
		item := hardware.Pairing{ID: sensorPairKey(row.assetID, row.principal), Name: row.name, Paired: row.pairing != nil,
			CanPair: row.source != nil && (row.principal == "" || msg.principalPairing)}
		if row.source != nil {
			item.Address = row.source.IPAddress
			item.Detail = "SensorLink"
			if row.source.WendyLite {
				item.Detail = "Wendy Lite"
			}
		}
		if row.pairing != nil {
			item.Connected = row.pairing.Connected
		}
		if row.principal != "" && !msg.principalPairing {
			item.Detail = "Update the Agent to pair this device"
		}
		out.Items = append(out.Items, item)
	}
	for _, source := range msg.devices {
		if source.Sensorlink && source.AssetID <= 0 && sensorSourcePrincipal(source) == "" {
			out.Items = append(out.Items, hardware.Pairing{ID: "unenrolled:" + source.IPAddress + ":" + source.DisplayName, Name: source.DisplayName,
				Address: source.IPAddress, Detail: "Enroll this device in your organization before pairing"})
		}
	}
	return out, nil
}

func (policy Policy) PairSensor(ctx context.Context, conn *grpcclient.AgentConnection, id string, remove bool) error {
	h := policy.sensorHandler(ctx, conn)
	msg := h.load(ctx)
	if msg.pairingsErr != nil {
		return msg.pairingsErr
	}
	for _, row := range sensorPairRows(msg.devices, msg.pairings) {
		if sensorPairKey(row.assetID, row.principal) != id {
			continue
		}
		if remove {
			if row.pairing == nil {
				return errors.New("this device is not paired")
			}
			return h.remove(ctx, row.assetID, row.principal)
		}
		if row.principal != "" && !msg.principalPairing {
			return errors.New("update the Agent to pair this device identity")
		}
		if row.source == nil {
			return errors.New("this device is no longer discoverable; scan again")
		}
		_, err := h.add(ctx, *row.source)
		return err
	}
	if msg.discoveryErr != nil {
		return msg.discoveryErr
	}
	return errors.New("this device is no longer available; scan again")
}

func Cameras(ctx context.Context, conn *grpcclient.AgentConnection) (hardware.Pairings, error) {
	if err := preflight(ctx, conn); err != nil {
		return hardware.Pairings{}, err
	}
	devices, err := camera.DiscoverForPairing(ctx, conn.VideoService)
	if err != nil {
		return hardware.Pairings{}, err
	}
	out := hardware.Pairings{}
	for _, d := range devices {
		if d.GetTransport() != pb.VideoTransport_VIDEO_TRANSPORT_IP {
			continue
		}
		name := d.GetName()
		if name == "" {
			name = fmt.Sprintf("Camera %d", d.GetId())
		}
		out.Items = append(out.Items, hardware.Pairing{ID: fmt.Sprint(d.GetId()), CameraID: d.GetId(), Name: name,
			Address: d.GetAddress(), Detail: "IP camera", Paired: d.GetHasCredentials(), Connected: d.GetOnline(), CanPair: true})
	}
	return out, nil
}

func PairCamera(ctx context.Context, conn *grpcclient.AgentConnection, id uint32, username, password string, remove bool) error {
	if err := preflight(ctx, conn); err != nil {
		return err
	}

	if remove {
		return camera.Forget(ctx, conn.VideoService, id)
	}
	if strings.TrimSpace(username) == "" {
		return errors.New("enter a camera username")
	}
	return camera.Pair(ctx, conn.VideoService, id, strings.TrimSpace(username), password)
}

type Scan struct {
	Devices                   []models.DiscoveredDevice
	LocalNetwork              bool
	Pairings                  []*agentpbv2.SensorPairing
	DiscoveryErr, PairingsErr error
	PrincipalPairing          bool
}

func (p Policy) session(c agentpbv2.WendySensorPairingServiceClient) *sensorPairHandler {
	return &sensorPairHandler{client: c, discoverLocal: p.DiscoverLocal, orgIDs: p.OrgIDs, tenantIDs: p.TenantIDs}
}

func (p Policy) Scan(ctx context.Context, c agentpbv2.WendySensorPairingServiceClient) Scan {
	r := p.session(c).load(ctx)
	return Scan{r.devices, r.localNetwork, r.pairings, r.discoveryErr, r.pairingsErr, r.principalPairing}
}
func (p Policy) Discover(ctx context.Context, c agentpbv2.WendySensorPairingServiceClient) ([]models.DiscoveredDevice, bool, error) {
	return p.session(c).discoverSources(ctx)
}
func (p Policy) Add(ctx context.Context, c agentpbv2.WendySensorPairingServiceClient, source models.DiscoveredDevice, name string, sensors []string) (*agentpbv2.SensorPairing, error) {
	h := p.session(c)
	h.name = name
	h.sensors = sensors
	return h.add(ctx, source)
}
