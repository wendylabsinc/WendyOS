// Package usbsetup detects tethered devices that need host network configuration without modifying the host.
package usbsetup

import "fmt"

// Notice explains how to configure a tethered device using a terminal.
// An empty interface name produces no notice.
func Notice(iface string) string {
	if iface == "" {
		return ""
	}
	return fmt.Sprintf("A Wendy device is connected over USB (%s), but this host's link to it isn't configured, so it can't be reached yet. Run `wendy discover` in a terminal and accept the USB setup prompt (it needs sudo).", iface)
}

// PendingNotice reports a USB gadget that needs manual setup on this host.
func PendingNotice() string {
	return Notice(PendingInterface())
}
