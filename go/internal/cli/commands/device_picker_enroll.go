package commands

import (
	"context"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// Filter before merging. Network discovery can beat the USB probe or still
// report a previous enrollment UUID after the board has been reset.
func enrollmentPickerItems(items []tui.PickerItem) []tui.PickerItem {
	eligible := make([]tui.PickerItem, 0, len(items))
	for _, item := range items {
		entry, _ := item.Value.(*pickerEntry)
		if entry != nil && entry.mergedDevice != nil {
			d := entry.mergedDevice
			switch {
			case d.Mesh != nil && d.Mesh.Platform == "Lite",
				d.LAN != nil && d.LAN.WendyLite,
				d.Bluetooth != nil && !d.Bluetooth.IsWendyAgent():
				continue
			case len(d.Externals) > 0 && d.Externals[0].ProviderKey == "wendy-lite":
				board := d.Externals[0]
				if board.ConnectionType() != "USB" {
					continue
				}
				item.Address = board.ConnectionInfo["serialPort"]
			}
		}
		eligible = append(eligible, item)
	}
	return eligible
}

var (
	connectPickerEnrollmentFn = func(ctx context.Context, item *tui.PickerItem, suppressUpdateCheck bool) (*SelectedDevice, error) {
		return connectLocalPickerChoice(withUnboundSetupSelection(ctx), item, suppressUpdateCheck)
	}
	promptPickerEnrollmentWifiFn = promptWifiIfNeeded
	runPickerEnrollmentFn        = runEnrollDevice
)

// enrollLocalPickerDevice runs device enroll after the picker has released the
// terminal. Resolve the captured row directly: consulting --device or the saved
// default here could enroll a different device than the one the user highlighted.
func enrollLocalPickerDevice(ctx context.Context, item *tui.PickerItem, auth *config.AuthConfig, suppressUpdateCheck bool) error {
	if auth == nil {
		return config.ErrNotLoggedIn
	}
	if len(auth.Certificates) == 0 {
		return fmt.Errorf("selected auth entry has no certificates; re-run 'wendy auth login'")
	}

	return runWithEnrollmentTarget(ctx, func() (*SelectedDevice, error) {
		return connectPickerEnrollmentFn(ctx, item, suppressUpdateCheck)
	}, func(target *SelectedDevice) error {
		conn, err := connectFromSelectedDevice(target, resolveConfig{suppressProvisioningHint: true})
		if err != nil {
			return err
		}
		// The Wi-Fi prompt asks before sending a password over an unverified
		// setup connection.
		if err := promptPickerEnrollmentWifiFn(context.WithValue(ctx, wifiCredentialTargetKey{}, target), conn); err != nil {
			return err
		}
		if target.recordEnrollmentBinding != nil {
			ctx = context.WithValue(ctx, enrollmentBindingRecorderKey{}, target.recordEnrollmentBinding)
		}
		return runPickerEnrollmentFn(ctx, conn, auth, "", 0)
	})
}
