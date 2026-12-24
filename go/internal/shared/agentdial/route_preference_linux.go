//go:build linux

package agentdial

import (
	"net"
	"os"
	"path/filepath"
	"strings"
)

func networkInterfaceRoutePreference(name string) RoutePreference {
	name = strings.TrimSpace(name)
	if name == "" || filepath.Base(name) != name {
		return RouteUnknown
	}
	iface, err := net.InterfaceByName(name)
	if err != nil || iface.Flags&net.FlagLoopback != 0 {
		return RouteUnknown
	}
	if _, err := os.Stat(filepath.Join("/sys/class/net", name, "wireless")); err == nil {
		return RouteWireless
	}
	return RouteWired
}
