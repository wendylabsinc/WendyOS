//go:build linux && !android

package usbsetup

import (
	"net"
	"os/exec"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
)

// PendingInterface returns a single unconfigured USB gadget interface or
// an empty string if no unambiguous host action is available.
func PendingInterface() string {
	return detectUnconfiguredUSBGadget(discovery.USBNetworkInterfaceNames, interfaceAddrs, usbSetupProfileExists)
}

func interfaceAddrs(name string) ([]net.Addr, error) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return nil, err
	}
	return iface.Addrs()
}

// usbSetupProfileExists reports whether this flow already created the profile
// for the gadget on iface, so discovery doesn't re-offer setup while the link
// is still coming up. Absence (or no NetworkManager) is treated as "not set
// up".
func usbSetupProfileExists(iface string) bool {
	mac, err := InterfaceMAC(iface)
	if err != nil {
		return false
	}
	conn := ConnectionName(mac)
	nmcliPath, err := exec.LookPath("nmcli")
	if err != nil {
		return false
	}
	out, err := exec.Command(nmcliPath, "-t", "-f", "NAME", "connection", "show").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == conn {
			return true
		}
	}
	return false
}
