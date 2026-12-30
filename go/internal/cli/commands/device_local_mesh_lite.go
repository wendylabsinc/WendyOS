package commands

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/mesh"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"google.golang.org/protobuf/encoding/protojson"
)

type liteNetUpdater interface {
	ApplyNet(context.Context, models.ExternalDevice, mesh.Update) (*litepb.WendyComNetStatus, error)
}

type liteNetProvider interface {
	NetStatus(context.Context, models.ExternalDevice) (*litepb.WendyComNetStatus, error)
	ConfigureNet(context.Context, models.ExternalDevice, func(*litepb.WendyComNetConfig) error) (*litepb.WendyComNetStatus, error)
}

var legacyLiteLimitFlags = []struct{ name, help string }{
	{"max-links", "the device-wide capacity on current firmware is fixed; configure individual carriers"},
	{"ble-links", "use --ble-max-links and --ble-outgoing-links on current firmware"},
	{"wifi-links", "use --wifi-max-links and --wifi-outgoing-links on current firmware"},
	{"nan-links", "use --nan-max-links and --nan-outgoing-links on supported firmware"},
	{"espnow-links", "use --espnow-outgoing-links on current firmware"},
}

func inspectLiteNet(cmd *cobra.Command, target *SelectedDevice) error {
	provider, ok := target.Provider.(liteNetProvider)
	if !ok {
		return fmt.Errorf("selected provider does not support Wendy Net settings")
	}
	status, err := provider.NetStatus(cmd.Context(), *target.External)
	if err != nil {
		return err
	}
	return printLiteNetStatus(cmd, status)
}

func configureLiteNet(cmd *cobra.Command, target *SelectedDevice, update mesh.Update) error {
	provider, ok := target.Provider.(liteNetUpdater)
	if !ok {
		return fmt.Errorf("selected provider does not support Wendy Net settings")
	}
	if err := update.ValidateLite(); err != nil {
		return meshFlagError(err)
	}
	status, err := provider.ApplyNet(cmd.Context(), *target.External, update)
	if err != nil {
		return meshFlagError(err)
	}
	return printLiteNetStatus(cmd, status)
}

func printLiteNetStatus(cmd *cobra.Command, status *litepb.WendyComNetStatus) error {
	if status == nil {
		return fmt.Errorf("device returned no Wendy Net status")
	}
	if status.GetRestarting() {
		fmt.Fprintln(cmd.ErrOrStderr(), "Wendy Net settings applied; the device is restarting to change its carrier or BLE profile. Reconnect after it boots.")
	}
	if jsonOutput {
		body, err := (protojson.MarshalOptions{Indent: "  ", EmitUnpopulated: true}).Marshal(status)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), string(body))
		return err
	}
	config := status.GetDesired()
	if status.EspnowSupported != nil {
		cmd.Printf("ESP-NOW: %t (supported: %t, applied: %t)\nESP-NOW channel: %d (effective: %d)\nESP-NOW active links: %d\n",
			config.GetEspnow(), status.GetEspnowSupported(), status.GetApplied().GetEspnow(),
			config.GetEspnowChannel(), status.GetEspnowEffectiveChannel(), status.GetEspnowActiveLinks())
		if config.GetEspnowLimits() == nil {
			cmd.Printf("ESP-NOW outgoing limit: %d\n", config.GetEspnowLinks())
		}
		if config != nil && config.EspnowRate != nil {
			cmd.Printf("ESP-NOW preferred unicast rate: %d Mbit/s\n", int(config.GetEspnowRate()))
		}
		if status.GetEspnowError() != 0 {
			cmd.Printf("ESP-NOW error: 0x%x\n", status.GetEspnowError())
		}
	}

	cmd.Printf("BLE profile: %s\n", strings.ToLower(strings.TrimPrefix(config.GetBleProfile().String(), "WENDY_COM_BLE_")))
	cmd.Printf("Participate: %t\nBLE: %t\nInfrastructure Wi-Fi: %t\nNAN: %t\nState: %s\nActive carriers: %d\n",
		config.GetEnabled(), config.GetBle(), config.GetInfrastructureWifi(), config.GetNan(),
		strings.ToLower(strings.TrimPrefix(status.GetState().String(), "WENDY_COM_NET_")), status.GetActiveLinks())
	if config != nil && config.Ethernet != nil {
		cmd.Printf("Ethernet: %t\n", config.GetEthernet())
	}
	if config.GetWifiLimits() == nil && config.GetBleLimits() == nil && config.GetEspnowLimits() == nil &&
		config.GetNanLimits() == nil && config.GetEthernetLimits() == nil {
		cmd.Printf("Legacy carrier limit: %d\nBLE limit: %d\nWi-Fi limit: %d\nNAN limit: %d\n", config.GetMaxLinks(), config.GetBleLinks(), config.GetWifiLinks(), config.GetNanLinks())
	} else {
		cmd.Printf("Device mesh slot capacity: %d\n", config.GetMaxLinks())
	}
	printMeshLimit(cmd, "Wi-Fi", config.GetWifiLimits())
	printMeshLimit(cmd, "Ethernet", config.GetEthernetLimits())
	printMeshLimit(cmd, "BLE", config.GetBleLimits())
	printMeshLimit(cmd, "NAN", config.GetNanLimits())
	printMeshLimit(cmd, "ESP-NOW", config.GetEspnowLimits())
	return nil
}
