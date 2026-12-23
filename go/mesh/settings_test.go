package mesh

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type meshRPCs struct {
	grpc.ClientConnInterface
	calls            []string
	saved, confirmed *pb.LocalMeshConfiguration
	radioErr         error
	patch            *pb.ConfigureLocalMeshRequest
}

func (m *meshRPCs) Invoke(_ context.Context, method string, request, response any, _ ...grpc.CallOption) error {
	switch method {
	case pb.WendyLocalMeshAdminService_GetLocalMeshStatus_FullMethodName:
		m.calls = append(m.calls, "read")
		response.(*pb.LocalMeshStatus).Configured = m.saved
	case pb.WendyBluetoothService_ConfigureBluetoothRadio_FullMethodName:
		m.calls = append(m.calls, request.(*pb.ConfigureBluetoothRadioRequest).GetMeshMode())
		return m.radioErr
	case pb.WendyLocalMeshAdminService_ConfigureLocalMesh_FullMethodName:
		m.calls = append(m.calls, "write")
		m.patch = request.(*pb.ConfigureLocalMeshRequest)
		response.(*pb.LocalMeshStatus).Configured = m.confirmed
	default:
		return errors.New("unexpected RPC")
	}
	return nil
}

func TestConfigureValidatesCapabilitiesBeforeRadioAndWrite(t *testing.T) {
	current := &pb.LocalMeshConfiguration{LiteUsb: proto.Bool(true)}
	update := Update{BLEMode: proto.String("coded-s2"), LiteUSB: proto.Bool(false)}
	for _, tc := range []struct {
		name     string
		saved    *pb.LocalMeshConfiguration
		radioErr error
		want     []string
	}{
		{"unsupported", nil, nil, []string{"read"}},
		{"radio refused", current, errors.New("refused"), []string{"read", "coded-s2"}},
		{"applied", current, nil, []string{"read", "coded-s2", "write"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := &meshRPCs{saved: tc.saved, radioErr: tc.radioErr}
			_, err := Configure(t.Context(), cc, update)
			if !slices.Equal(cc.calls, tc.want) {
				t.Fatalf("calls %v, want %v", cc.calls, tc.want)
			}
			if (err == nil) != (cc.patch != nil) || (tc.radioErr != nil && !errors.Is(err, tc.radioErr)) {
				t.Fatalf("unexpected result %v", err)
			}
			if err == nil && !proto.Equal(cc.patch, &pb.ConfigureLocalMeshRequest{LiteUsb: proto.Bool(false), Ble: proto.Bool(true)}) {
				t.Fatalf("wrong patch: %v", cc.patch)
			}
		})
	}
}

func TestConfigureNeedsBandConfirmation(t *testing.T) {
	cc := &meshRPCs{saved: &pb.LocalMeshConfiguration{NanHighBand: &pb.WiFiAwareDataBand{}, NanLowBand: &pb.WiFiAwareDataBand{}}}
	_, err := Configure(t.Context(), cc, Update{NANLowBand: &pb.WiFiAwareDataBand{Channel: proto.Uint32(0)}})
	if err == nil || !strings.Contains(err.Error(), "did not confirm") || cc.patch.GetNanLowBand().Channel == nil || cc.patch.GetNanHighBand() != nil {
		t.Fatalf("patch=%v err=%v", cc.patch, err)
	}
}

func TestConfigureOffPreservesRadioProfile(t *testing.T) {
	cc := new(meshRPCs)
	_, err := Configure(t.Context(), cc, Update{BLEMode: proto.String("off")})
	if err != nil || !slices.Equal(cc.calls, []string{"write"}) || cc.patch.Ble == nil || cc.patch.GetBle() {
		t.Fatalf("calls=%v patch=%v err=%v", cc.calls, cc.patch, err)
	}
}

type liteSettings struct {
	reads   int
	saved   *litepb.WendyComNetStatus
	written *litepb.WendyComNetConfig
}

func (s *liteSettings) GetNetStatus(time.Duration) (*litepb.WendyComNetStatus, error) {
	s.reads++
	return s.saved, nil
}
func (s *liteSettings) SetNetConfig(config *litepb.WendyComNetConfig, _ time.Duration) (*litepb.WendyComNetStatus, error) {
	s.written = config
	return &litepb.WendyComNetStatus{Desired: config}, nil
}

func TestConfigureLiteChecksOneSnapshot(t *testing.T) {
	saved := &litepb.WendyComNetConfig{Enabled: true, EspnowRate: litepb.WendyComEspnowRate_WENDY_COM_ESPNOW_RATE_DEFAULT.Enum(), WifiLimits: &litepb.WendyComNetLinkLimits{Outgoing: proto.Uint32(1), Max: proto.Uint32(3)}}
	client := &liteSettings{saved: &litepb.WendyComNetStatus{Desired: saved, EspnowSupported: proto.Bool(true)}}
	update := Update{ESPNowRate: proto.String("6"), WiFiLinks: LinkLimits{Outgoing: proto.Uint32(0)}}
	if _, err := ConfigureLite(t.Context(), client, update); err != nil {
		t.Fatal(err)
	}
	got := client.written
	if client.reads != 1 || got == nil || !got.Enabled || got.WifiLimits.Outgoing == nil || got.WifiLimits.GetOutgoing() != 0 || got.WifiLimits.GetMax() != 3 ||
		got.GetEspnowRate() != litepb.WendyComEspnowRate_WENDY_COM_ESPNOW_RATE_6_MBPS {
		t.Fatalf("reads=%d written=%v", client.reads, got)
	}
	if saved.WifiLimits.GetOutgoing() != 1 || saved.GetEspnowRate() != litepb.WendyComEspnowRate_WENDY_COM_ESPNOW_RATE_DEFAULT {
		t.Fatal("mutated saved snapshot")
	}
}

func TestConfigureLiteRejectsUnsupportedOrIncompleteChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		update Update
		reads  int
	}{
		{"agent only", Update{LiteUSB: proto.Bool(true)}, 0},
		{"unknown mode", Update{BLEMode: proto.String("invalid")}, 0},
		{"legacy conflict", Update{WiFiLinks: LinkLimits{Legacy: proto.Uint32(1), Max: proto.Uint32(3)}}, 1},
		{"capacity", Update{WiFiLinks: LinkLimits{Outgoing: proto.Uint32(3)}}, 1},
		{"missing ESP-NOW capability", Update{ESPNow: proto.Bool(true)}, 1},
		{"unsupported profile", Update{BLEMode: proto.String("coded-s8")}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &liteSettings{saved: &litepb.WendyComNetStatus{Desired: &litepb.WendyComNetConfig{WifiLimits: &litepb.WendyComNetLinkLimits{Max: proto.Uint32(2)}}}}
			_, err := ConfigureLite(t.Context(), client, tc.update)
			if err == nil || client.reads != tc.reads || client.written != nil {
				t.Fatalf("reads=%d written=%v err=%v", client.reads, client.written, err)
			}
		})
	}
}

func TestEditLiteCancellationPreservesSnapshot(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := &liteSettings{saved: &litepb.WendyComNetStatus{Desired: &litepb.WendyComNetConfig{}}}
	_, err := EditLite(ctx, client, func(cfg *litepb.WendyComNetConfig) error { cfg.Enabled = true; cancel(); return nil })
	if !errors.Is(err, context.Canceled) || client.written != nil || client.saved.Desired.Enabled {
		t.Fatalf("cancelled update: %v", err)
	}
}
