//go:build linux

package meshcatalog

import (
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
)

// lanAdmissionRescan bounds how long a link change can go unnoticed, and how
// often a burst of connections rescans the links.
const lanAdmissionRescan = 2 * time.Second

// PhysicalLANAdmission returns the check for host listeners that serve the
// physical LAN. It admits loopback and the host itself, and clients that
// arrive over an Ethernet or Wi-Fi link for one of those links' addresses.
// Apps arrive through their bridges and Wendy Net peers through the mesh, so
// they are refused whatever address they dial.
func PhysicalLANAdmission() func(local netip.Addr, ifindex int) bool {
	a := &lanAdmission{
		scan: func() ([]localmesh.PhysicalLANInterface, error) {
			return localmesh.ScanPhysicalLANInterfaces(true, true)
		},
		loopback: func(index int) bool {
			iface, err := net.InterfaceByIndex(index)
			return err == nil && iface.Flags&net.FlagLoopback != 0
		},
	}
	return a.admit
}

type lanAdmission struct {
	scan     func() ([]localmesh.PhysicalLANInterface, error)
	loopback func(index int) bool
	now      func() time.Time

	mu      sync.Mutex
	scanned time.Time
	links   map[int]bool
	addrs   []netip.Addr
}

func (a *lanAdmission) admit(local netip.Addr, ifindex int) bool {
	local = local.Unmap().WithZone("")
	if local.IsLoopback() {
		return true
	}
	if ifindex == 0 {
		return false
	}
	// The host reaching one of its own addresses arrives on loopback.
	if a.loopback(ifindex) {
		return true
	}
	links, addrs := a.current()
	return links[ifindex] && slices.Contains(addrs, local)
}

func (a *lanAdmission) current() (map[int]bool, []netip.Addr) {
	now := time.Now
	if a.now != nil {
		now = a.now
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.links != nil && now().Sub(a.scanned) < lanAdmissionRescan {
		return a.links, a.addrs
	}
	interfaces, err := a.scan()
	if err != nil {
		// Refuse this client, but scan again for the next one.
		return nil, nil
	}
	links, addrs := map[int]bool{}, []netip.Addr(nil)
	for _, iface := range interfaces {
		links[iface.Index] = true
		if ip, ok := netip.AddrFromSlice(iface.IP); ok {
			addrs = append(addrs, ip.Unmap())
		}
	}
	a.links, a.addrs, a.scanned = links, addrs, now()
	return links, addrs
}
