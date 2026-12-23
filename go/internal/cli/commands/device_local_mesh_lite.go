package commands

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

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

var liteNetOnlyFlags = func() []string {
	flags := []string{"espnow", "espnow-channel", "espnow-outgoing-links", "espnow-max-links", "espnow-rate"}
	for _, flag := range legacyLiteLimitFlags {
		flags = append(flags, flag.name)
	}
	return flags
}()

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

func configureLiteNet(cmd *cobra.Command, target *SelectedDevice) error {
	provider, ok := target.Provider.(liteNetProvider)
	if !ok {
		return fmt.Errorf("selected provider does not support Wendy Net settings")
	}
	for _, name := range []string{"roam", "share-uplink", "lite-usb", "tcp-outgoing-links", "tcp-max-links"} {
		if cmd.Flags().Changed(name) {
			return fmt.Errorf("--%s is not supported by Wendy Lite", name)
		}
	}
	changed := hasMeshLimitFlags(cmd)
	for _, name := range append([]string{"participate", "ble", "ble-mode", "infrastructure-wifi", "nan", "ethernet"}, liteNetOnlyFlags...) {
		changed = changed || cmd.Flags().Changed(name)
	}
	if !changed {
		return fmt.Errorf("specify a Wendy Net setting; omitted settings are preserved")
	}
	for _, flag := range []string{"espnow", "espnow-channel", "espnow-links", "espnow-rate"} {
		if cmd.Flags().Changed(flag) {
			status, err := provider.NetStatus(cmd.Context(), *target.External)
			if err != nil {
				return err
			}
			if status == nil || status.EspnowSupported == nil {
				return fmt.Errorf("device firmware does not expose ESP-NOW settings")
			}
			if cmd.Flags().Changed("espnow-rate") && (status.GetDesired() == nil || status.GetDesired().EspnowRate == nil) {
				return fmt.Errorf("device firmware does not expose ESP-NOW rate settings")
			}
			break
		}
	}
	status, err := provider.ConfigureNet(cmd.Context(), *target.External, func(config *litepb.WendyComNetConfig) error {
		return updateLiteNetConfig(cmd, config)
	})
	if err != nil {
		return err
	}
	return printLiteNetStatus(cmd, status)
}

func updateLiteNetConfig(cmd *cobra.Command, config *litepb.WendyComNetConfig) error {
	if cmd.Flags().Changed("ethernet") {
		if config.Ethernet == nil {
			return fmt.Errorf("this device does not support the Ethernet mesh carrier")
		}
		enabled, _ := cmd.Flags().GetBool("ethernet")
		config.Ethernet = proto.Bool(enabled)
	}
	if cmd.Flags().Changed("espnow-rate") {
		value, err := cmd.Flags().GetString("espnow-rate")
		if err != nil {
			return err
		}
		name := "WENDY_COM_ESPNOW_RATE_DEFAULT"
		if value != "default" {
			name = "WENDY_COM_ESPNOW_RATE_" + value + "_MBPS"
		}
		rate, ok := litepb.WendyComEspnowRate_value[name]
		if !ok {
			return fmt.Errorf("invalid ESP-NOW rate %q, choose default, 1, 2, 6, 12 or 24", value)
		}
		config.EspnowRate = litepb.WendyComEspnowRate(rate).Enum()
	}
	if cmd.Flags().Changed("espnow") {
		value, err := cmd.Flags().GetBool("espnow")
		if err != nil {
			return err
		}
		config.Espnow = proto.Bool(value)
	}
	if cmd.Flags().Changed("espnow-channel") {
		value, err := cmd.Flags().GetUint32("espnow-channel")
		if err != nil {
			return err
		}
		config.EspnowChannel = proto.Uint32(value)
	}

	if cmd.Flags().Changed("ble-mode") {
		if cmd.Flags().Changed("ble") {
			return fmt.Errorf("choose --ble-mode or --ble, not both")
		}
		mode, _ := cmd.Flags().GetString("ble-mode")
		switch mode {
		case "off":
			config.Ble = false
		case "normal":
			config.Ble = true
			config.BleProfile = litepb.WendyComBleProfile_WENDY_COM_BLE_NORMAL
		case "coded-s2":
			config.Ble = true
			config.BleProfile = litepb.WendyComBleProfile_WENDY_COM_BLE_CODED_S2
		case "coded-s8":
			config.Ble = true
			config.BleProfile = litepb.WendyComBleProfile_WENDY_COM_BLE_CODED_S8
		default:
			return fmt.Errorf("--ble-mode must be off, normal, coded-s2 or coded-s8")
		}
	}
	for _, flag := range []struct {
		name string
		to   *bool
	}{{"participate", &config.Enabled}, {"ble", &config.Ble}, {"infrastructure-wifi", &config.InfrastructureWifi}, {"nan", &config.Nan}} {
		if cmd.Flags().Changed(flag.name) {
			value, err := cmd.Flags().GetBool(flag.name)
			if err != nil {
				return err
			}
			*flag.to = value
		}
	}
	// Write the exact legacy fields. Firmware that advertises pairs also
	// recognizes edits to their legacy projections in a read/modify/write.
	for _, field := range []struct {
		flag string
		to   *uint32
	}{
		{"max-links", &config.MaxLinks}, {"ble-links", &config.BleLinks},
		{"wifi-links", &config.WifiLinks}, {"nan-links", &config.NanLinks},
	} {
		if cmd.Flags().Changed(field.flag) {
			*field.to, _ = cmd.Flags().GetUint32(field.flag)
		}
	}
	if cmd.Flags().Changed("espnow-links") {
		value, _ := cmd.Flags().GetUint32("espnow-links")
		config.EspnowLinks = proto.Uint32(value)
	}
	for _, field := range []struct {
		name   string
		limits *litepb.WendyComNetLinkLimits
	}{
		{"wifi", config.WifiLimits}, {"ble", config.BleLimits}, {"nan", config.NanLimits},
		{"espnow", config.EspnowLimits}, {"ethernet", config.EthernetLimits},
	} {
		out, total := meshLimitFlags(cmd, field.name)
		if out == nil && total == nil {
			continue
		}
		if cmd.Flags().Changed(field.name + "-links") {
			return fmt.Errorf("choose either the legacy --%s-links flag or the per-carrier limit flags for %s", field.name, field.name)
		}
		if field.limits == nil {
			return fmt.Errorf("this device does not support %s link limits", field.name)
		}
		if out != nil {
			field.limits.Outgoing = out
		}
		if total != nil {
			field.limits.Max = total
		}
		if field.limits.GetMax() == 0 || field.limits.GetOutgoing() > field.limits.GetMax() {
			return fmt.Errorf("%s link limits (outgoing=%d, max=%d) require 0 <= outgoing <= max and max >= 1", field.name, field.limits.GetOutgoing(), field.limits.GetMax())
		}
	}
	return nil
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
