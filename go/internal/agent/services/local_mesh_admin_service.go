package services

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"sync"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsharing"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

type LocalMeshRuntimeStatus struct {
	CarrierConfig      string
	Carriers           map[string]string
	Available          bool
	State, Detail      string
	AuthenticatedPeers int
	GatewayPrincipal   string
}

// LocalMeshAdminService serializes partial updates from every listener. The
// carrier document also contains manually configured TCP pairs, which are
// retained byte-for-byte in meaning when NAN or BLE is toggled.
type LocalMeshAdminService struct {
	pb.UnimplementedWendyLocalMeshAdminServiceServer
	mu          sync.Mutex
	sharingPath string
	carrierPath string
	identity    func() (meshid.Tenant, meshid.Device)
	runtime     func() LocalMeshRuntimeStatus
	topology    func() localmesh.NodeSnapshot
	logger      *zap.Logger
}

func NewLocalMeshAdminService(logger *zap.Logger, configDir string, identity func() (meshid.Tenant, meshid.Device)) *LocalMeshAdminService {
	return &LocalMeshAdminService{logger: logger, sharingPath: filepath.Join(configDir, "nan-mesh.json"),
		carrierPath: filepath.Join(configDir, localmesh.CarrierConfigName), identity: identity}
}

// SetRuntimeStatusSource should be called before service listeners start. A
// nil source reports saved intent as pending; it never claims active radios.
func (s *LocalMeshAdminService) SetRuntimeStatusSource(source func() LocalMeshRuntimeStatus) {
	s.mu.Lock()
	s.runtime = source
	s.mu.Unlock()
}

// authorize admits only a user certificate in this device's tenant. It gates
// ConfigureLocalMesh, whose audit log names that user.
func (s *LocalMeshAdminService) authorize(ctx context.Context) (meshid.Device, error) {
	actor, err := userIdentityFromContext(ctx, "administering wendy net")
	if err != nil {
		return meshid.Device{}, err
	}
	tenant, device, err := s.enrolledIdentity()
	if err != nil {
		return meshid.Device{}, err
	}
	if actor.TenantUUID == "" || actor.TenantUUID != tenant.UUID().String() {
		return meshid.Device{}, status.Error(codes.PermissionDenied, "wendy net administration requires a user in this device's tenant")
	}
	return device, nil
}

// authorizeRead gates the read-only RPCs. Beyond what authorize admits, it
// admits the local admin socket: that caller has no certificate, but reaching
// the socket is already full-agent authority (see onLocalAdminSocket), so
// withholding this device's own Wendy Net view from it protects nothing. The
// plaintext provisioning listener has no certificate either, but it is TCP, so
// it falls through to authorize and is refused. Writes stay user-only, as
// SetBuildHostEnabled does: they change which radios run and what this device
// offers its tenant, and the audit log should name the person who did that.
func (s *LocalMeshAdminService) authorizeRead(ctx context.Context) (meshid.Device, error) {
	if p, ok := peer.FromContext(ctx); ok && onLocalAdminSocket(p) {
		_, device, err := s.enrolledIdentity()
		return device, err
	}
	return s.authorize(ctx)
}

// enrolledIdentity re-reads the device identity on every call, because
// enrollment can replace it while the agent runs.
func (s *LocalMeshAdminService) enrolledIdentity() (meshid.Tenant, meshid.Device, error) {
	if s.identity == nil {
		return meshid.Tenant{}, meshid.Device{}, status.Error(codes.FailedPrecondition, "device identity unavailable")
	}
	tenant, device := s.identity()
	if tenant == (meshid.Tenant{}) || device == (meshid.Device{}) {
		return meshid.Tenant{}, meshid.Device{}, status.Error(codes.FailedPrecondition, "device must be enrolled")
	}
	return tenant, device, nil
}

func (s *LocalMeshAdminService) read(device meshid.Device) (meshsharing.Config, localmesh.TCPConfig, string, error) {
	sharing, err := meshsharing.LoadConfig(s.sharingPath)
	if err != nil {
		return meshsharing.Config{}, localmesh.TCPConfig{}, "", err
	}
	snapshot, err := localmesh.ReadTCPConfigSnapshot(s.carrierPath)
	if err != nil {
		return meshsharing.Config{}, localmesh.TCPConfig{}, "", err
	}
	carriers, err := localmesh.ParseTCPConfig(snapshot, device)
	if err != nil {
		return meshsharing.Config{}, localmesh.TCPConfig{}, "", err
	}
	if carriers == nil {
		return sharing, localmesh.TCPConfig{NANSchedule: localmesh.LoadNANSchedule(s.carrierPath)}, string(snapshot), nil
	}
	return sharing, *carriers, string(snapshot), nil
}

func reportedLimits(limits localmesh.CarrierLimits) *pb.LocalMeshCarrierLimits {
	report := func(carrier string) *pb.LocalMeshLinkLimits {
		effective := limits.Effective(carrier)
		outgoing, total := uint32(effective.Outgoing), uint32(effective.Total)
		return &pb.LocalMeshLinkLimits{Outgoing: &outgoing, Max: &total}
	}
	return &pb.LocalMeshCarrierLimits{Wifi: report(localmesh.CarrierInfrastructureWiFi), Ethernet: report(localmesh.CarrierEthernet),
		Ble: report("ble"), Nan: report("nan"), Tcp: report("tcp")}
}

func updateCarrierLimits(current localmesh.CarrierLimits, patch *pb.LocalMeshCarrierLimits) (localmesh.CarrierLimits, error) {
	if patch.Espnow != nil {
		return nil, fmt.Errorf("ESP-NOW link limits require a supported Wendy Lite device")
	}
	next := maps.Clone(current)
	if next == nil {
		next = make(localmesh.CarrierLimits)
	}
	changed := false
	for _, field := range []struct {
		name   string
		limits *pb.LocalMeshLinkLimits
	}{
		{localmesh.CarrierInfrastructureWiFi, patch.Wifi}, {localmesh.CarrierEthernet, patch.Ethernet},
		{"ble", patch.Ble}, {"nan", patch.Nan}, {"tcp", patch.Tcp},
	} {
		if field.limits == nil {
			continue
		}
		if field.limits.Outgoing == nil && field.limits.Max == nil {
			return nil, fmt.Errorf("%s requires outgoing or max", field.name)
		}
		effective := current.Effective(field.name)
		pair := localmesh.LinkLimits{Outgoing: uint32(effective.Outgoing), Max: uint32(effective.Total)}
		if field.limits.Outgoing != nil {
			pair.Outgoing = *field.limits.Outgoing
		}
		if field.limits.Max != nil {
			pair.Max = *field.limits.Max
		}
		next[field.name] = pair
		changed = true
	}
	if !changed {
		return nil, fmt.Errorf("specify a carrier link limit")
	}
	return next, next.Validate()
}

// savedIntent reports the saved configuration with no runtime observation.
// Participation stays pending until the runtime reports on it.
func savedIntent(sharing meshsharing.Config, carriers localmesh.TCPConfig) *pb.LocalMeshStatus {
	schedule := carriers.NANSchedule.Effective()
	state, detail := "disabled", "Wendy net is disabled."
	if sharing.Participate {
		state, detail = "pending-runtime", "Configuration is saved; awaiting runtime state."
		if !carriers.HasCarrier() {
			state, detail = "waiting", "All carriers are disabled."
		}
	}
	liteUSB := carriers.LiteUSBEnabled()
	return &pb.LocalMeshStatus{Configured: &pb.LocalMeshConfiguration{
		Participate: sharing.Participate, Roam: sharing.Roam, ShareUplink: sharing.ShareUplink,
		Nan: carriers.NAN, Ble: carriers.BLE, Ethernet: carriers.Ethernet, InfrastructureWifi: carriers.InfrastructureWiFi,
		NanLowBand: configuredNANBand(schedule.LowBand), NanHighBand: configuredNANBand(schedule.HighBand),
		LiteUsb: &liteUSB, Limits: reportedLimits(carriers.Limits), TcpListen: carriers.Listen, ConfiguredTcpPeers: uint32(len(carriers.Peers)),
	}, State: state, Detail: detail}
}

func configuredNANBand(band localmesh.NANDataBand) *pb.WiFiAwareDataBand {
	return &pb.WiFiAwareDataBand{Enabled: &band.Enabled, Channel: &band.Channel, Slots: &band.Slots}
}

func updateNANBand(band *localmesh.NANDataBand, update *pb.WiFiAwareDataBand) {
	if update == nil {
		return
	}
	if update.Enabled != nil {
		band.Enabled = *update.Enabled
	}
	if update.Channel != nil {
		band.Channel = *update.Channel
	}
	if update.Slots != nil {
		band.Slots = *update.Slots
	}
}

// describeCarriers combines saved choices with the last observed state of
// enabled carriers. Disabled settings take precedence over a draining runtime.
func describeCarriers(out *pb.LocalMeshStatus, carriers localmesh.TCPConfig, observed map[string]string) *pb.LocalMeshStatus {
	var details []string
	for _, carrier := range []struct {
		id, label  string
		configured bool
	}{
		{localmesh.CarrierEthernet, "Ethernet", carriers.Ethernet},
		{localmesh.CarrierInfrastructureWiFi, "Infrastructure Wi-Fi", carriers.InfrastructureWiFi},
		{"ble", "Bluetooth", carriers.BLE},
		{"nan", "Wi-Fi Aware", carriers.NAN},
		{localmesh.CarrierLiteUSB, "Lite USB", carriers.LiteUSBEnabled()},
		{"tcp", "TCP", carriers.Listen != "" || len(carriers.Peers) != 0},
		{"tls", "TLS", carriers.TLSListen != ""},
	} {
		if !carrier.configured && (carrier.id == "tcp" || carrier.id == "tls") {
			continue
		}
		state := "disabled"
		if out.GetConfigured().GetParticipate() && carrier.configured {
			state = observed[carrier.id]
			if state == "" {
				state = "starting"
			}
		}
		details = append(details, carrier.label+": "+state)
	}
	if state := observed["local-net"]; state != "" {
		details = append(details, "Local net: "+state)
	}
	detail := "Carriers: " + strings.Join(details, "; ") + "."
	if out.Detail != "" {
		detail += " " + out.Detail
	}
	out.Detail = detail
	return out
}

func (s *LocalMeshAdminService) response(sharing meshsharing.Config, carriers localmesh.TCPConfig, snapshot string) *pb.LocalMeshStatus {
	out := savedIntent(sharing, carriers)
	var observed map[string]string
	if s.runtime != nil {
		runtime := s.runtime()
		observed = runtime.Carriers
		// Ignore observations from the old carrier or participation policy
		// until the supervisor has applied the saved configuration.
		if (runtime.CarrierConfig != "" && runtime.CarrierConfig != snapshot) ||
			(sharing.Participate && runtime.State == "disabled") ||
			(!sharing.Participate && len(observed) != 0) {
			return describeCarriers(out, carriers, nil)
		}
		out.RuntimeAvailable = runtime.Available
		if runtime.State != "" {
			out.State = runtime.State
		}
		if runtime.State != "" || runtime.Detail != "" {
			out.Detail = runtime.Detail
		}
		if runtime.AuthenticatedPeers > 0 {
			out.AuthenticatedPeers = uint32(runtime.AuthenticatedPeers)
		}
		out.GatewayPrincipal = runtime.GatewayPrincipal
	}
	return describeCarriers(out, carriers, observed)
}

func (s *LocalMeshAdminService) GetLocalMeshStatus(ctx context.Context, _ *pb.GetLocalMeshStatusRequest) (*pb.LocalMeshStatus, error) {
	device, err := s.authorizeRead(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sharing, carriers, snapshot, err := s.read(device)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "reading wendy net configuration: %v", err)
	}
	return s.response(sharing, carriers, snapshot), nil
}

func (s *LocalMeshAdminService) ConfigureLocalMesh(ctx context.Context, req *pb.ConfigureLocalMeshRequest) (*pb.LocalMeshStatus, error) {
	device, err := s.authorize(ctx)
	if err != nil {
		return nil, err
	}
	if req == nil {
		req = &pb.ConfigureLocalMeshRequest{}
	}
	shareChanged := req.Participate != nil || req.Roam != nil || req.ShareUplink != nil
	carrierChanged := req.Limits != nil || req.Nan != nil || req.Ble != nil || req.Ethernet != nil || req.InfrastructureWifi != nil || req.LiteUsb != nil
	if !shareChanged && !carrierChanged && req.NanLowBand == nil && req.NanHighBand == nil {
		return nil, status.Error(codes.InvalidArgument, "specify at least one wendy net setting")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sharing, carriers, _, err := s.read(device)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "reading wendy net configuration: %v", err)
	}
	previous, previousCarriers := sharing, carriers
	previousSchedule := carriers.NANSchedule.Effective()
	schedule := previousSchedule
	updateNANBand(&schedule.LowBand, req.NanLowBand)
	updateNANBand(&schedule.HighBand, req.NanHighBand)
	if err := schedule.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if req.Participate != nil {
		sharing.Participate = *req.Participate
	}
	if req.Roam != nil {
		sharing.Roam = *req.Roam
	}
	if req.ShareUplink != nil {
		sharing.ShareUplink = *req.ShareUplink
	}
	if req.Nan != nil {
		carriers.NAN = *req.Nan
	}
	if req.Ble != nil {
		carriers.BLE = *req.Ble
	}
	if req.Ethernet != nil {
		carriers.Ethernet = *req.Ethernet
	}
	if req.InfrastructureWifi != nil {
		carriers.InfrastructureWiFi = *req.InfrastructureWifi
	}
	if req.LiteUsb != nil {
		carriers.LiteUSB = req.LiteUsb
	}
	if req.Limits != nil {
		carriers.Limits, err = updateCarrierLimits(carriers.Limits, req.Limits)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}
	if err = sharing.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	// When joining from disabled, install the requested carriers before
	// publishing participation. When leaving, withdraw participation first.
	carriersFirst := carrierChanged && !previous.Participate && sharing.Participate
	if carriersFirst {
		if err = meshsharing.SaveCarrierConfig(s.carrierPath, device, carriers); err != nil {
			return nil, status.Errorf(codes.Internal, "saving wendy net carriers: %v", err)
		}
	}
	if shareChanged {
		if err = meshsharing.SaveConfig(s.sharingPath, sharing); err != nil {
			if carriersFirst {
				err = errors.Join(err, meshsharing.SaveCarrierConfig(s.carrierPath, device, previousCarriers))
			}
			return nil, status.Errorf(codes.Internal, "saving wendy net sharing policy: %v", err)
		}
	}
	if carrierChanged && !carriersFirst {
		if err = meshsharing.SaveCarrierConfig(s.carrierPath, device, carriers); err != nil {
			if shareChanged {
				err = errors.Join(err, meshsharing.SaveConfig(s.sharingPath, previous))
			}
			return nil, status.Errorf(codes.Internal, "saving wendy net carriers: %v", err)
		}
	}
	// An explicit band request can repair an unreadable sidecar even when
	// the requested values match the defaults already in use.
	bandRequested := req.NanLowBand != nil || req.NanHighBand != nil
	if schedule != previousSchedule || (bandRequested && carriers.NANSchedule == nil) {
		if err = meshsharing.SaveNANSchedule(s.carrierPath, schedule); err != nil {
			err = errors.Join(err, meshsharing.SaveNANSchedule(s.carrierPath, previousSchedule))
			if carrierChanged {
				err = errors.Join(err, meshsharing.SaveCarrierConfig(s.carrierPath, device, previousCarriers))
			}
			if shareChanged {
				err = errors.Join(err, meshsharing.SaveConfig(s.sharingPath, previous))
			}
			return nil, status.Errorf(codes.Internal, "saving Wi-Fi Aware schedule: %v", err)
		}
		carriers.NANSchedule = &schedule
	}
	if s.logger != nil {
		actor, _ := userIdentityFromContext(ctx, "wendy net configuration")
		s.logger.Info("wendy net configuration saved", zap.String("actorTenant", actor.TenantUUID), zap.String("actorUser", actor.EntityID),
			zap.Bool("participate", sharing.Participate), zap.Bool("roam", sharing.Roam), zap.Bool("shareUplink", sharing.ShareUplink),
			zap.Bool("nan", carriers.NAN), zap.Any("nanSchedule", schedule), zap.Bool("ble", carriers.BLE),
			zap.Bool("ethernet", carriers.Ethernet), zap.Bool("infrastructureWifi", carriers.InfrastructureWiFi), zap.Bool("liteUSB", carriers.LiteUSBEnabled()))
	}
	// The runtime polls the saved documents. Even an unchanged request can be
	// a retry before it applies the previous change. Always acknowledge saved
	// intent; GetLocalMeshStatus provides runtime observations.
	return describeCarriers(savedIntent(sharing, carriers), carriers, nil), nil
}
