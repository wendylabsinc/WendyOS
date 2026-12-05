//go:build linux || darwin

package localmesh

import (
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
)

// tcpInterfaceCarrier classifies the address selected by the established socket.
// An mDNS response may have arrived on a different interface.
func tcpInterfaceCarrier(addr *net.TCPAddr) string {
	if addr.IP == nil || addr.IP.IsLoopback() || addr.IP.IsUnspecified() {
		return "tcp"
	}
	interfaces, _ := net.Interfaces()
	name := tcpSocketInterface(addr, interfaces, (*net.Interface).Addrs)
	if name == "" {
		return "tcp"
	}
	if addr.IP.IsLinkLocalUnicast() {
		for _, usb := range discovery.USBDirectCandidates() {
			if usb.Interface == name {
				return "usb"
			}
		}
	}
	return cachedLANCarrier(name)
}

// Classifying Wi-Fi runs iw or networksetup. Reuse a recent answer so
// reconnects on the same interface do not repeat it during link attach.
const lanCarrierTTL = 30 * time.Second

var classifyTCPLANCarrier = tcpLANCarrier

var lanCarriers struct {
	sync.Mutex
	byName map[string]lanCarrierEntry
}

type lanCarrierEntry struct {
	carrier string
	at      time.Time
}

func cachedLANCarrier(name string) string {
	lanCarriers.Lock()
	entry, ok := lanCarriers.byName[name]
	lanCarriers.Unlock()
	if ok && time.Since(entry.at) < lanCarrierTTL {
		return entry.carrier
	}
	carrier := classifyTCPLANCarrier(name)
	lanCarriers.Lock()
	if lanCarriers.byName == nil {
		lanCarriers.byName = map[string]lanCarrierEntry{}
	}
	lanCarriers.byName[name] = lanCarrierEntry{carrier, time.Now()}
	lanCarriers.Unlock()
	return carrier
}

// Match the socket's own address, including IPv6 scope. An address assigned
// to multiple interfaces without a distinguishing zone is ambiguous.
func tcpSocketInterface(addr *net.TCPAddr, interfaces []net.Interface, addresses func(*net.Interface) ([]net.Addr, error)) string {
	matched := ""
	for i := range interfaces {
		iface := &interfaces[i]
		if addr.Zone != "" && addr.Zone != iface.Name && addr.Zone != strconv.Itoa(iface.Index) {
			continue
		}
		addrs, err := addresses(iface)
		if err != nil {
			continue
		}
		for _, assigned := range addrs {
			network, ok := assigned.(*net.IPNet)
			if ok && network.IP.Equal(addr.IP) {
				if matched != "" {
					return ""
				}
				matched = iface.Name
				break
			}
		}
	}
	return matched
}
