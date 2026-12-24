package commands

import (
	"context"
	"errors"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/mesh"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

var runLocalMeshChecklist = tui.RunChecklist

func chooseMeshSettings(ctx context.Context, current *pb.LocalMeshConfiguration) (mesh.Update, error) {
	var req mesh.Update
	type choice struct {
		key, label, description string
		current                 bool
		dest                    **bool
	}
	fields := []choice{
		{"participate", "Participate", "Join and relay Wendy Net; disabling keeps carrier choices", current.GetParticipate(), &req.Participate},
		{"roam", "Use Wendy Net Internet", "Use a peer's Internet when this device has no independent uplink", current.GetRoam(), &req.Roam},
		{"share-uplink", "Share Internet", "Offer this device's independent uplink to peers", current.GetShareUplink(), &req.ShareUplink},
		{"nan", "Wi-Fi Aware", "Discover and connect over NAN", current.GetNan(), &req.NAN},
		{"ble", "Bluetooth", "Connect over BLE L2CAP", current.GetBle(), &req.BLE},
		{"ethernet", "Ethernet", "Discover local peers over Ethernet", current.GetEthernet(), &req.Ethernet},
		{"infrastructure-wifi", "Wi-Fi network", "Discover local peers on the connected Wi-Fi network", current.GetInfrastructureWifi(), &req.InfrastructureWiFi},
	}
	if current.LiteUsb != nil {
		fields = append(fields, choice{"lite-usb", "Lite USB", "Discover attached Wendy Lite relays over USB", current.GetLiteUsb(), &req.LiteUSB})
	}
	items := make([]tui.ChecklistItem, 0, len(fields))
	for _, field := range fields {
		items = append(items, tui.ChecklistItem{Label: field.label, Description: field.description, Value: field.key, Selected: field.current})
	}
	selected, err := runLocalMeshChecklist("Wendy Net settings: Enter to save, Ctrl+C to cancel", items, tea.WithContext(ctx))
	if errors.Is(err, tui.ErrCancelled) {
		return mesh.Update{}, ErrUserCancelled
	}
	if err != nil {
		return mesh.Update{}, err
	}
	enabled := make(map[string]bool, len(selected))
	for _, item := range selected {
		enabled[item.Value] = true
	}

	for _, field := range fields {
		value := enabled[field.key]
		if value != field.current {
			*field.dest = &value
		}
	}

	return req, nil
}
