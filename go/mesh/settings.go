package mesh

import (
	"context"
	"errors"
	"fmt"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// ErrBLEConflict means an explicit enable switch and a radio mode were both supplied.
var ErrBLEConflict = errors.New("select only one BLE setting")

// ErrBLEMode means the supplied mode is unknown.
var ErrBLEMode = errors.New("BLE mode must be off, normal, coded-s2 or coded-s8")

// UnsupportedSetting identifies a field that cannot be applied on a platform.
type UnsupportedSetting struct {
	Name string
	Lite bool // true when the selected device runs Wendy Lite
}

func (e *UnsupportedSetting) Error() string {
	if e.Lite {
		return fmt.Sprintf("%s is not supported by Wendy Lite", e.Name)
	}
	return fmt.Sprintf("%s applies to Wendy Lite peers", e.Name)
}

// LinkLimits updates one carrier. A nil field preserves its saved value.
// Legacy is the single-count field on earlier Wendy Lite firmware.
type LinkLimits struct {
	Outgoing, Max, Legacy *uint32
}

func (l LinkLimits) agent() *pb.LocalMeshLinkLimits {
	if l.Outgoing == nil && l.Max == nil {
		return nil
	}
	return &pb.LocalMeshLinkLimits{Outgoing: l.Outgoing, Max: l.Max}
}

// Update describes a partial change to Wendy Net. Nil fields preserve the
// corresponding saved settings, including when other carriers are disabled.
// An explicit false or zero is a change.
type Update struct {
	Participate, Roam, ShareUplink                  *bool
	NAN, BLE, Ethernet, InfrastructureWiFi, LiteUSB *bool
	// BLEMode selects off, normal, coded-s2 or coded-s8. Set either BLE or BLEMode.
	BLEMode                            *string
	NANLowBand, NANHighBand            *pb.WiFiAwareDataBand
	WiFiLinks, BLELinks, EthernetLinks LinkLimits
	NANLinks, TCPLinks, ESPNowLinks    LinkLimits
	// These fields are specific to Wendy Lite.
	ESPNow                        *bool
	ESPNowChannel, LegacyMaxLinks *uint32
	ESPNowRate                    *string
}

// Empty reports whether there are no settings to change.
func (u Update) Empty() bool { return u == Update{} }

// ValidateBLE checks the radio profile selection before a device is contacted.
func (u Update) ValidateBLE() error {
	if u.BLEMode == nil {
		return nil
	}
	if u.BLE != nil {
		return ErrBLEConflict
	}
	switch *u.BLEMode {
	case "off", "normal", "coded-s2", "coded-s8":
		return nil
	default:
		return ErrBLEMode
	}
}

func (u Update) bands() bool { return u.NANLowBand != nil || u.NANHighBand != nil }

// AgentRequest converts the requested changes to an agent patch. Use Configure
// to apply it, since radio profiles and firmware checks require separate RPCs.
func (u Update) AgentRequest() (*pb.ConfigureLocalMeshRequest, error) {
	if u.Empty() {
		return nil, errors.New("specify a Wendy Net setting; omitted settings are preserved")
	}
	if err := u.ValidateBLE(); err != nil {
		return nil, err
	}
	for _, field := range []struct {
		name    string
		changed bool
	}{
		{"espnow", u.ESPNow != nil}, {"espnow-channel", u.ESPNowChannel != nil},
		{"espnow-outgoing-links", u.ESPNowLinks.Outgoing != nil}, {"espnow-max-links", u.ESPNowLinks.Max != nil},
		{"espnow-rate", u.ESPNowRate != nil},
		{"max-links", u.LegacyMaxLinks != nil}, {"ble-links", u.BLELinks.Legacy != nil},
		{"wifi-links", u.WiFiLinks.Legacy != nil}, {"nan-links", u.NANLinks.Legacy != nil}, {"espnow-links", u.ESPNowLinks.Legacy != nil},
		{"ethernet-links", u.EthernetLinks.Legacy != nil}, {"tcp-links", u.TCPLinks.Legacy != nil},
	} {
		if field.changed {
			return nil, &UnsupportedSetting{Name: field.name}
		}
	}
	req := &pb.ConfigureLocalMeshRequest{
		Participate: u.Participate, Roam: u.Roam, ShareUplink: u.ShareUplink,
		Nan: u.NAN, Ble: u.BLE, Ethernet: u.Ethernet, InfrastructureWifi: u.InfrastructureWiFi, LiteUsb: u.LiteUSB,
		NanLowBand: u.NANLowBand, NanHighBand: u.NANHighBand,
	}
	if u.BLEMode != nil {
		enabled := *u.BLEMode != "off"
		req.Ble = &enabled
	}
	limits := &pb.LocalMeshCarrierLimits{
		Wifi: u.WiFiLinks.agent(), Ethernet: u.EthernetLinks.agent(), Ble: u.BLELinks.agent(),
		Nan: u.NANLinks.agent(), Tcp: u.TCPLinks.agent(),
	}
	if limits.Wifi != nil || limits.Ethernet != nil || limits.Ble != nil || limits.Nan != nil || limits.Tcp != nil {
		req.Limits = limits
	}
	return req, nil
}

// Configure checks firmware support before applying a partial update over a
// caller-owned connection. Enabling a BLE profile sets the radio before the
// mesh carrier. If the second RPC fails, the profile may already be active.
func Configure(ctx context.Context, cc grpc.ClientConnInterface, u Update) (*pb.LocalMeshStatus, error) {
	return configure(ctx, cc, u, nil)
}

// Edit reads the saved settings once, then calls choose to select a change.
// Returning an empty update skips the write and returns nil status and error.
func Edit(ctx context.Context, cc grpc.ClientConnInterface, choose func(*pb.LocalMeshConfiguration) (Update, error)) (*pb.LocalMeshStatus, error) {
	if cc == nil || choose == nil {
		return nil, errors.New("a connection and settings editor are required")
	}
	status, err := pb.NewWendyLocalMeshAdminServiceClient(cc).GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	if err != nil {
		return nil, fmt.Errorf("reading Wendy Net settings: %w", err)
	}
	current := status.GetConfigured()
	if current == nil {
		return nil, errors.New("agent returned no saved Wendy Net settings")
	}
	update, err := choose(proto.Clone(current).(*pb.LocalMeshConfiguration))
	if err != nil || update.Empty() {
		return nil, err
	}
	return configure(ctx, cc, update, status)
}

func configure(ctx context.Context, cc grpc.ClientConnInterface, u Update, current *pb.LocalMeshStatus) (*pb.LocalMeshStatus, error) {
	req, err := u.AgentRequest()
	if err != nil {
		return nil, err
	}
	if cc == nil {
		return nil, errors.New("Wendy Net settings require a WendyOS agent")
	}
	client := pb.NewWendyLocalMeshAdminServiceClient(cc)
	if u.bands() || req.Limits != nil || req.LiteUsb != nil {
		if current == nil {
			current, err = client.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
			if err != nil {
				return nil, err
			}
		}
		saved := current.GetConfigured()
		if req.LiteUsb != nil && (saved == nil || saved.LiteUsb == nil) {
			return nil, errors.New("this agent does not support the Lite USB setting")
		}
		if req.Limits != nil && saved.GetLimits() == nil {
			return nil, errors.New("this agent does not support per-carrier link limits")
		}
		if u.bands() && (saved.GetNanLowBand() == nil || saved.GetNanHighBand() == nil) {
			return nil, errors.New("this WendyOS agent does not support Wi-Fi Aware data band settings")
		}
	}
	if u.BLEMode != nil && *u.BLEMode != "off" {
		if _, err := pb.NewWendyBluetoothServiceClient(cc).ConfigureBluetoothRadio(ctx, &pb.ConfigureBluetoothRadioRequest{MeshMode: *u.BLEMode}); err != nil {
			return nil, err
		}
	}
	response, err := client.ConfigureLocalMesh(ctx, req)
	if err != nil {
		return nil, err
	}
	if u.bands() && (response.GetConfigured().GetNanLowBand() == nil || response.GetConfigured().GetNanHighBand() == nil) {
		return nil, errors.New("the agent did not confirm the Wi-Fi Aware data band settings")
	}
	return response, nil
}
