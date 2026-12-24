package liteconnect

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/ble"
	"github.com/wendylabsinc/wendy/go/internal/shared/ble/permission"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

const liteBLESelectorPrefix = "wendy-lite:ble:"

var readSelectedLiteBLEInfo = ble.ReadLiteInfoAt
var preflightSelectedLiteBLE = permission.Preflight

// ResolveLiteBLESelector selects one physical BLE address without opening serial
// discovery or browsing other providers. GATT supplies the ordinary untrusted
// selection metadata; Connect still authenticates the TLS peer.
// On macOS the address is a CoreBluetooth UUID; elsewhere it is a BLE MAC.
func ResolveLiteBLESelector(ctx context.Context, selector string) (models.ExternalDevice, bool, error) {
	if !strings.HasPrefix(selector, liteBLESelectorPrefix) {
		return models.ExternalDevice{}, false, nil
	}
	address := strings.TrimPrefix(selector, liteBLESelectorPrefix)
	if address == "" {
		return models.ExternalDevice{}, true, fmt.Errorf("physical BLE selector requires an address after %s", liteBLESelectorPrefix)
	}
	if err := ctx.Err(); err != nil {
		return models.ExternalDevice{}, true, err
	}
	if err := preflightSelectedLiteBLE(ctx); err != nil {
		return models.ExternalDevice{}, true, err
	}
	timeout := 10 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < timeout {
			timeout = remaining
		}
	}
	if err := ctx.Err(); err != nil {
		return models.ExternalDevice{}, true, err
	}
	info, err := readSelectedLiteBLEInfo(address, timeout)
	if err != nil {
		return models.ExternalDevice{}, true, fmt.Errorf("reading selected Wendy Lite BLE info: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return models.ExternalDevice{}, true, err
	}
	device := BLEDevice(discovery.BLELiteDevice{Address: address, Info: *info})
	device.ID = selector
	return device, true, nil
}

// BLEDevice maps a Wendy Lite board found over BLE to an
// ExternalDevice. The PSM the board published travels with the row, but a 0 is
// no problem: ConnectViaBLE reads the info service itself and falls back to
// liteclient.DefaultL2CAPPSM.
func BLEDevice(dev discovery.BLELiteDevice) models.ExternalDevice {
	// Like LAN's principal=, the advertised principal only picks the pin; the
	// TLS leaf must still match it. Without one, Connect asks Cloud.
	var tenant, enrolledDeviceID string
	if identity, err := certs.ParseDevicePrincipal(dev.Info.Principal); err == nil {
		tenant, enrolledDeviceID = identity.TenantUUID, identity.EntityID
	}
	return models.ExternalDevice{
		ID:          fmt.Sprintf("wendy-lite:%s", dev.Address),
		DisplayName: bleLiteDisplayName(dev),
		ProviderKey: "wendy-lite",
		ConnectionInfo: map[string]string{
			"type":     "BLE",
			"deviceId": dev.Info.DeviceID,
			"name":     dev.Info.DeviceName,
			"address":  dev.Address,
			"psm":      strconv.FormatUint(uint64(dev.Info.PSM), 10),
			"mtls":     fmt.Sprintf("%t", dev.Info.MTLSEnabled),
			"tenantId": tenant,
			// The device UUID from the advertised principal.
			"enrolledDeviceId": enrolledDeviceID,
		},
		IsWendyDevice: true,
	}
}

// bleLiteDisplayName picks the friendliest label the board offered. The
// identity characteristics are best-effort reads (see ble.ReadLiteInfo), so
// each one can be empty; the advertised local name is the last real fallback
// before the generic label the other BLE paths already use.
func bleLiteDisplayName(dev discovery.BLELiteDevice) string {
	for _, name := range []string{dev.Info.DisplayName, dev.Info.DeviceName, dev.Name} {
		if name != "" {
			return name
		}
	}
	return "Wendy Lite"
}
