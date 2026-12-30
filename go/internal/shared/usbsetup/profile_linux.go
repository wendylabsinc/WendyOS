//go:build linux

package usbsetup

import (
	"fmt"
	"net"
	"strings"
)

// ConnectionPrefix identifies Wendy's NetworkManager profiles.
const ConnectionPrefix = "wendy-usb"

// InterfaceMAC returns the MAC address of iface, which the profile binds to.
func InterfaceMAC(iface string) (net.HardwareAddr, error) {
	link, err := net.InterfaceByName(iface)
	if err != nil {
		return nil, fmt.Errorf("looking up %s: %w", iface, err)
	}
	if len(link.HardwareAddr) == 0 {
		return nil, fmt.Errorf("%s has no MAC address to bind the profile to", iface)
	}
	return link.HardwareAddr, nil
}

// ConnectionName names the profile for the gadget whose host-side interface
// has this MAC, so every tethered device gets its own profile.
func ConnectionName(mac net.HardwareAddr) string {
	return ConnectionPrefix + "-" + strings.ReplaceAll(mac.String(), ":", "")
}
