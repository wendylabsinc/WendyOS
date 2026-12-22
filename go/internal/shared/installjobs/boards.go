package installjobs

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/rcm"
	"github.com/wendylabsinc/wendy/go/osimage"
)

// ThorDeviceType is the manifest key / --device-type for the AGX Thor.
const ThorDeviceType = "jetson-agx-thor"

// OrinDeviceType is the manifest key / --device-type for the AGX Orin. Unlike
// Thor it supports two install modes: the NVMe disk image (regular drive
// flow) and the onboard-eMMC USB-recovery flash (--storage emmc).
const OrinDeviceType = "jetson-agx-orin"

// OrinNanoDeviceType is the manifest key for the Orin Nano.
const OrinNanoDeviceType = "jetson-orin-nano"

// IsT234RecoveryDevice reports whether a board uses Orin recovery.
func IsT234RecoveryDevice(deviceType string) bool {
	return deviceType == OrinDeviceType || deviceType == OrinNanoDeviceType
}

// Catalog fetches the release catalog or a specific PR preview.
func Catalog(ctx context.Context, pr int) (*osimage.Catalog, error) {
	if pr > 0 {
		return osimage.FetchPRCatalog(ctx, pr)
	}
	return osimage.FetchCatalog(ctx)
}

// ResolveDeviceType maps a device type that the manifest marks as an
// alias to the device and storage it stands for.
func ResolveDeviceType(ctx context.Context, deviceType, storage string, pr int, fetch func(context.Context, int) (*osimage.Catalog, error)) (string, string, error) {
	if deviceType == "" {
		return deviceType, storage, nil
	}
	main, err := fetch(ctx, pr)
	if err != nil {
		// No alias is known without the manifest; the steps that need it report the failure.
		return deviceType, storage, nil
	}
	return osimage.ResolveAlias(main, deviceType, storage)
}

// OrinRecoveryMatch selects only recovery devices whose module family matches
// the install's device type: T234 modules share a chip but each SKU has its own
// recovery PID, and a jetson-orin-nano install must never pick up an AGX Orin
// sitting in recovery on the same host (or vice versa).
func OrinRecoveryMatch(deviceType string) func(rcm.RecoveryDevice) bool {
	if deviceType == OrinNanoDeviceType {
		return func(d rcm.RecoveryDevice) bool { return d.IsOrinNano() }
	}
	return func(d rcm.RecoveryDevice) bool { return d.IsOrinAGX() }
}
