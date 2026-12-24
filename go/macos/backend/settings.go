package backend

import (
	"errors"
	"fmt"
	"github.com/wendylabsinc/wendy/go/hardware"
	"strings"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"google.golang.org/protobuf/proto"
)

type NetworkSettings = hardware.NetworkSettings

type liteMeshConnection interface {
	GetNetStatus(time.Duration) (*litepb.WendyComNetStatus, error)
	SetNetConfig(*litepb.WendyComNetConfig, time.Duration) (*litepb.WendyComNetStatus, error)
}

func (b *Backend) NetworkSettings(session uint64) (NetworkSettings, error) {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return NetworkSettings{}, errors.New("select a device first")
	}
	if err := b.validSession(session); err != nil {
		return NetworkSettings{}, err
	}
	if b.lite != nil {
		client, ok := b.lite.(liteMeshConnection)
		if !ok {
			return NetworkSettings{}, errors.New("mesh settings are unavailable on this connection")
		}
		status, err := client.GetNetStatus(10 * time.Second)
		if err != nil {
			return NetworkSettings{}, err
		}
		if status.GetDesired() == nil {
			return NetworkSettings{}, errors.New("device returned no saved mesh settings")
		}
		config := status.GetDesired()
		state := strings.ToLower(strings.TrimPrefix(status.GetState().String(), "WENDY_COM_NET_"))
		if status.GetState() == litepb.WendyComNetState_WENDY_COM_NET_RUNNING && status.GetActiveLinks() == 0 {
			state = "Waiting for peers"
		}
		mesh := &pb.LocalMeshStatus{
			Configured: &pb.LocalMeshConfiguration{Participate: config.Enabled, Ble: config.Ble, InfrastructureWifi: config.InfrastructureWifi, Nan: config.Nan},
			State:      state, RuntimeAvailable: status.GetState() == litepb.WendyComNetState_WENDY_COM_NET_RUNNING,
			AuthenticatedPeers: status.GetActiveLinks(),
		}
		if status.GetErrorCode() != 0 {
			mesh.Detail = fmt.Sprintf("Device reported mesh error %d.", status.GetErrorCode())
		}
		return NetworkSettings{Mesh: mesh}, nil
	}
	conn, err := b.connection(session)
	if err != nil {
		return NetworkSettings{}, err
	}
	return hardware.ReadNetworkSettings(ctx, conn.Conn), nil
}

func (b *Backend) JoinWiFi(session uint64, ssid, password string, security int32, hidden bool) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return errors.New("select a device first")
	}
	if err := b.validSession(session); err != nil {
		return err
	}
	if b.lite != nil {
		return b.joinLiteWiFi(ssid, password)
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	_, err = hardware.JoinWiFi(ctx, conn.Conn, ssid, password, pb.WiFiSecurityType(security), hidden)
	return err
}

type WiFiJoinOutcome = hardware.WiFiJoinOutcome

const (
	WiFiJoinUnconfirmed = hardware.WiFiJoinUnconfirmed
	WiFiJoinNotSent     = hardware.WiFiJoinNotSent
	WiFiJoinRejected    = hardware.WiFiJoinRejected
	WiFiJoinAccepted    = hardware.WiFiJoinAccepted
)

func (b *Backend) DisconnectWiFi(session uint64) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return errors.New("select a device first")
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	return hardware.DisconnectWiFi(ctx, conn.Conn)
}
func (b *Backend) ForgetWiFi(session uint64, ssid string) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return errors.New("select a device first")
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	return hardware.ForgetWiFi(ctx, conn.Conn, ssid)
}

// Uses the existing authenticated session, including Cloud tunnels. Never use
// Bluetooth onboarding for post-enrollment network management.
func (b *Backend) SetWiFiPriority(session uint64, ssid string, priority int32) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return errors.New("select a device first")
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	return hardware.SetWiFiPriority(ctx, conn.Conn, ssid, priority)
}

// Only changed fields are sent so unrelated saved settings are preserved.
func meshSettingsPatch(changed, enabled uint32) (*pb.ConfigureLocalMeshRequest, error) {
	if changed == 0 || changed & ^uint32(127) != 0 || enabled & ^uint32(127) != 0 {
		return nil, fmt.Errorf("invalid mesh settings update")
	}
	req := &pb.ConfigureLocalMeshRequest{}
	fields := []**bool{&req.Participate, &req.Roam, &req.ShareUplink, &req.Nan, &req.Ble, &req.Ethernet, &req.InfrastructureWifi}
	for i, field := range fields {
		if changed&(1<<i) != 0 {
			value := enabled&(1<<i) != 0
			*field = &value
		}
	}
	return req, nil
}
func (b *Backend) ConfigureMesh(session uint64, changed, enabled uint32) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return errors.New("select a device first")
	}
	if err := b.validSession(session); err != nil {
		return err
	}
	if b.lite != nil {
		if changed != 1 || enabled & ^uint32(1) != 0 {
			return errors.New("only mesh participation can be changed here on Wendy Lite")
		}
		client, ok := b.lite.(liteMeshConnection)
		if !ok {
			return errors.New("mesh settings are unavailable on this connection")
		}
		status, err := client.GetNetStatus(10 * time.Second)
		if err != nil {
			return err
		}
		if status.GetDesired() == nil {
			return errors.New("device returned no saved mesh settings")
		}
		// Read immediately before writing and preserve carriers, limits, and unknown fields.
		config := proto.Clone(status.Desired).(*litepb.WendyComNetConfig)
		config.Enabled = enabled&1 != 0
		updated, err := client.SetNetConfig(config, 20*time.Second)
		if err != nil {
			return err
		}
		if updated.GetDesired() == nil || updated.GetDesired().Enabled != config.Enabled {
			return errors.New("device did not confirm the mesh participation setting")
		}
		return nil
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	req, err := meshSettingsPatch(changed, enabled)
	if err != nil {
		return err
	}
	_, err = pb.NewWendyLocalMeshAdminServiceClient(conn.Conn).ConfigureLocalMesh(ctx, req)
	return err
}
