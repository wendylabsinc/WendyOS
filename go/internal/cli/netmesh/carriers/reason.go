package carriers

import (
	"context"
	"errors"
	"os"
	"runtime"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/ble/scan"
)

// UnavailableReason reduces a local discovery error to a fixed code. Never
// send backend error strings, interface names or device addresses to clients.
func UnavailableReason(name string, err error) string {
	switch name {
	case BLE:
		switch {
		case errors.Is(err, scan.PermissionDenied), errors.Is(err, os.ErrPermission):
			return "bluetooth_permission_denied"
		case errors.Is(err, scan.Restricted):
			return "bluetooth_restricted"
		case errors.Is(err, scan.PoweredOff):
			return "bluetooth_powered_off"
		case errors.Is(err, scan.Unsupported):
			return "bluetooth_unsupported"
		case errors.Is(err, scan.NoAdapter):
			return "bluetooth_no_adapter"
		case errors.Is(err, scan.AdapterTimeout), errors.Is(err, context.DeadlineExceeded):
			return "bluetooth_startup_timeout"
		case errors.Is(err, scan.CheckFailed):
			return "bluetooth_check_failed"
		case errors.Is(err, scan.DiscoveryStopped):
			return "bluetooth_scan_stopped"
		default:
			return "bluetooth_scan_failed"
		}
	case "usb":
		return "usb_network_unavailable"
	case localmesh.CarrierLiteUSB:
		return "lite_usb_unavailable"
	case TCP, QUIC:
		if errors.Is(err, os.ErrPermission) {
			return "network_permission_denied"
		}
		if err != nil {
			return "network_discovery_failed"
		}
		return "network_unavailable"
	}
	return ""
}

// ReasonDetail only renders known codes, including when reading saved diagnostics.
func ReasonDetail(reason string) string {
	switch reason {
	case "bluetooth_permission_denied":
		switch runtime.GOOS {
		case "darwin":
			return "Bluetooth access denied. Allow your terminal in System Settings > Privacy & Security > Bluetooth."
		case "linux":
			return "Bluetooth access denied. Check your account’s BlueZ and system bus permissions."
		default:
			return "Bluetooth access denied. Allow Bluetooth access in Settings."
		}
	case "bluetooth_restricted":
		return "Bluetooth access is restricted by policy. Contact your administrator."
	case "bluetooth_powered_off":
		return "Bluetooth is turned off."
	case "bluetooth_unsupported":
		return "This computer does not support Bluetooth Low Energy."
	case "bluetooth_no_adapter":
		return "No matching Bluetooth adapter found."
	case "bluetooth_startup_timeout":
		return "Bluetooth startup timed out. Check the adapter and any permission prompt."
	case "bluetooth_check_failed":
		return "Could not verify Bluetooth access. Check your terminal’s Bluetooth permission, then restart Wendy Net."
	case "bluetooth_scan_stopped":
		return "Bluetooth discovery stopped."
	case "bluetooth_scan_failed":
		return "Bluetooth discovery could not start."
	case "usb_network_unavailable":
		return "No active USB network device detected."
	case "lite_usb_unavailable":
		return "No active Wendy Lite USB connection."
	case "network_permission_denied":
		return "Local network discovery was denied. Check network permissions."
	case "network_discovery_failed":
		return "Local network discovery failed."
	case "network_unavailable":
		return "No usable local network interface detected."
	}
	return ""
}
