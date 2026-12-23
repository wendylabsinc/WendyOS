package mesh

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"google.golang.org/protobuf/proto"
)

// ConflictingLimits identifies a carrier with both legacy and per-direction limits.
type ConflictingLimits struct{ Carrier string }

func (e *ConflictingLimits) Error() string {
	return fmt.Sprintf("choose either the legacy link count or the per-carrier limits for %s", e.Carrier)
}

// LiteClient is the settings portion of a connected Wendy Lite client.
// The caller owns the connection, including cancellation and close.
type LiteClient interface {
	GetNetStatus(time.Duration) (*litepb.WendyComNetStatus, error)
	SetNetConfig(*litepb.WendyComNetConfig, time.Duration) (*litepb.WendyComNetStatus, error)
}

const liteTimeout = 10 * time.Second

// ValidateLite rejects settings that cannot be represented on a Lite peer.
func (u Update) ValidateLite() error {
	if u.bands() {
		return errors.New("Wi-Fi Aware data band settings require a WendyOS agent")
	}
	for _, field := range []struct {
		name    string
		changed bool
	}{
		{"roam", u.Roam != nil}, {"share-uplink", u.ShareUplink != nil}, {"lite-usb", u.LiteUSB != nil},
		{"tcp-outgoing-links", u.TCPLinks.Outgoing != nil}, {"tcp-max-links", u.TCPLinks.Max != nil},
		{"tcp-links", u.TCPLinks.Legacy != nil}, {"ethernet-links", u.EthernetLinks.Legacy != nil},
	} {
		if field.changed {
			return &UnsupportedSetting{Name: field.name, Lite: true}
		}
	}
	if u.Empty() {
		return errors.New("specify a Wendy Net setting; omitted settings are preserved")
	}
	return u.ValidateBLE()
}

// ConfigureLite checks capabilities and applies changes to the same snapshot
// of saved settings. Unsupported features never trigger a write.
func ConfigureLite(ctx context.Context, client LiteClient, u Update) (*litepb.WendyComNetStatus, error) {
	if err := u.ValidateLite(); err != nil {
		return nil, err
	}
	return editLite(ctx, client, func(status *litepb.WendyComNetStatus, config *litepb.WendyComNetConfig) error {
		if u.ESPNow != nil || u.ESPNowChannel != nil || u.ESPNowLinks.Legacy != nil || u.ESPNowRate != nil {
			if status.EspnowSupported == nil {
				return errors.New("device firmware does not expose ESP-NOW settings")
			}
			if u.ESPNowRate != nil && config.EspnowRate == nil {
				return errors.New("device firmware does not expose ESP-NOW rate settings")
			}
		}
		return u.applyLite(config)
	})
}

// EditLite edits a private copy of the saved configuration, preserving unknown
// fields and rejecting unsupported BLE profiles before writing. Use ConfigureLite
// for partial updates that also need carrier capability checks.
func EditLite(ctx context.Context, client LiteClient, edit func(*litepb.WendyComNetConfig) error) (*litepb.WendyComNetStatus, error) {
	if edit == nil {
		return nil, errors.New("a settings editor is required")
	}
	return editLite(ctx, client, func(_ *litepb.WendyComNetStatus, config *litepb.WendyComNetConfig) error { return edit(config) })
}

func editLite(ctx context.Context, client LiteClient, edit func(*litepb.WendyComNetStatus, *litepb.WendyComNetConfig) error) (*litepb.WendyComNetStatus, error) {
	if client == nil {
		return nil, errors.New("Wendy Net settings require a connected Lite client")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	status, err := client.GetNetStatus(liteTimeout)
	if err != nil {
		return nil, err
	}
	if status.GetDesired() == nil {
		return nil, errors.New("device returned no saved Wendy Net settings; refusing to replace omitted settings")
	}
	config := proto.Clone(status.GetDesired()).(*litepb.WendyComNetConfig)
	if err := edit(status, config); err != nil {
		return nil, err
	}
	// Older firmware ignores unknown wire fields. Require explicit support
	// before sending a coded radio profile.
	profile := config.GetBleProfile()
	if profile != litepb.WendyComBleProfile_WENDY_COM_BLE_NORMAL &&
		(profile < 0 || profile > 2 || status.GetBleProfilesSupported()&(1<<uint32(profile)) == 0) {
		return nil, errors.New("the requested BLE profile is not supported by this firmware")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return client.SetNetConfig(config, liteTimeout)
}

// ApplyLite modifies saved settings in memory. Nil fields retain the saved
// value. All requested link limits are checked before any field is changed.
func (u Update) ApplyLite(config *litepb.WendyComNetConfig) error {
	if err := u.ValidateLite(); err != nil {
		return err
	}
	return u.applyLite(config)
}

func (u Update) applyLite(config *litepb.WendyComNetConfig) error {
	if config == nil {
		return errors.New("missing saved Wendy Net settings")
	}
	if u.Ethernet != nil && config.Ethernet == nil {
		return errors.New("this device does not support the Ethernet mesh carrier")
	}
	var rate *litepb.WendyComEspnowRate
	if u.ESPNowRate != nil {
		name := "WENDY_COM_ESPNOW_RATE_DEFAULT"
		if *u.ESPNowRate != "default" {
			name = "WENDY_COM_ESPNOW_RATE_" + *u.ESPNowRate + "_MBPS"
		}
		value, ok := litepb.WendyComEspnowRate_value[name]
		if !ok {
			return fmt.Errorf("invalid ESP-NOW rate %q, choose default, 1, 2, 6, 12 or 24", *u.ESPNowRate)
		}
		rate = litepb.WendyComEspnowRate(value).Enum()
	}
	carriers := []struct {
		name    string
		changes LinkLimits
		limits  *litepb.WendyComNetLinkLimits
	}{
		{"wifi", u.WiFiLinks, config.WifiLimits}, {"ble", u.BLELinks, config.BleLimits}, {"nan", u.NANLinks, config.NanLimits},
		{"espnow", u.ESPNowLinks, config.EspnowLimits}, {"ethernet", u.EthernetLinks, config.EthernetLimits},
	}
	for _, carrier := range carriers {
		l := carrier.changes
		if l.Outgoing == nil && l.Max == nil {
			continue
		}
		if l.Legacy != nil {
			return &ConflictingLimits{Carrier: carrier.name}
		}
		if carrier.limits == nil {
			return fmt.Errorf("this device does not support %s link limits", carrier.name)
		}
		out, total := carrier.limits.GetOutgoing(), carrier.limits.GetMax()
		if l.Outgoing != nil {
			out = *l.Outgoing
		}
		if l.Max != nil {
			total = *l.Max
		}
		if total == 0 || out > total {
			return fmt.Errorf("%s link limits (outgoing=%d, max=%d) require 0 <= outgoing <= max and max >= 1", carrier.name, out, total)
		}
	}
	for _, carrier := range carriers {
		if n := carrier.changes.Outgoing; n != nil {
			carrier.limits.Outgoing = proto.Uint32(*n)
		}
		if n := carrier.changes.Max; n != nil {
			carrier.limits.Max = proto.Uint32(*n)
		}
	}
	if u.Ethernet != nil {
		config.Ethernet = proto.Bool(*u.Ethernet)
	}
	if u.ESPNow != nil {
		config.Espnow = proto.Bool(*u.ESPNow)
	}
	if u.ESPNowChannel != nil {
		config.EspnowChannel = proto.Uint32(*u.ESPNowChannel)
	}
	if rate != nil {
		config.EspnowRate = rate
	}
	if u.BLEMode != nil {
		config.Ble = *u.BLEMode != "off"
		switch *u.BLEMode {
		case "normal":
			config.BleProfile = litepb.WendyComBleProfile_WENDY_COM_BLE_NORMAL
		case "coded-s2":
			config.BleProfile = litepb.WendyComBleProfile_WENDY_COM_BLE_CODED_S2
		case "coded-s8":
			config.BleProfile = litepb.WendyComBleProfile_WENDY_COM_BLE_CODED_S8
		}
	}
	if u.Participate != nil {
		config.Enabled = *u.Participate
	}
	if u.BLE != nil {
		config.Ble = *u.BLE
	}
	if u.InfrastructureWiFi != nil {
		config.InfrastructureWifi = *u.InfrastructureWiFi
	}
	if u.NAN != nil {
		config.Nan = *u.NAN
	}
	// Keep the exact legacy projections for earlier firmware.
	if u.LegacyMaxLinks != nil {
		config.MaxLinks = *u.LegacyMaxLinks
	}
	if u.WiFiLinks.Legacy != nil {
		config.WifiLinks = *u.WiFiLinks.Legacy
	}
	if u.BLELinks.Legacy != nil {
		config.BleLinks = *u.BLELinks.Legacy
	}
	if u.NANLinks.Legacy != nil {
		config.NanLinks = *u.NANLinks.Legacy
	}
	if u.ESPNowLinks.Legacy != nil {
		config.EspnowLinks = proto.Uint32(*u.ESPNowLinks.Legacy)
	}
	return nil
}
