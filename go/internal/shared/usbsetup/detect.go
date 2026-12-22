package usbsetup

import "net"

// ipv4Configured reports whether any address is an IPv4 address. A USB gadget
// link that still needs setup carries only an IPv6 link-local address (fe80::)
// and no IPv4; once configured it has a 169.254.x.x link-local address (or a
// hand-configured one), so any IPv4 means the host link is already up.
func ipv4Configured(addrs []net.Addr) bool {
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip != nil && ip.To4() != nil {
			return true
		}
	}
	return false
}

// detectUnconfiguredUSBGadget returns the name of a single USB gadget
// interface that is present but has no IPv4 address (so the host link still
// needs configuring), or "" when there is nothing to do. It is read-only and
// needs no privileges.
func detectUnconfiguredUSBGadget(usbGadgetIfaceNames func() ([]string, error), usbIfaceAddrs func(string) ([]net.Addr, error), usbSetupProfileExists func(string) bool) string {
	names, err := usbGadgetIfaceNames()
	if err != nil || len(names) != 1 {
		// 0 = no gadget present; >1 = ambiguous, never guess (the autonomous
		// flow has no --iface override for the user to disambiguate).
		return ""
	}
	name := names[0]
	addrs, err := usbIfaceAddrs(name)
	if err != nil || ipv4Configured(addrs) {
		return ""
	}
	// Don't re-prompt if we already created the profile and it's mid-bring-up.
	if usbSetupProfileExists(name) {
		return ""
	}
	return name
}
