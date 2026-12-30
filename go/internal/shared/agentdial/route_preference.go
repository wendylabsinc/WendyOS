package agentdial

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// RoutePreference ranks the host-side path an address would use. It is kept
// deliberately small: route discovery is a performance hint, never a reason to
// discard an address or weaken the authenticated dial ladder.
type RoutePreference uint8

const (
	RouteUnknown RoutePreference = iota
	RouteWireless
	RouteWired
)

func (driver *Dialer) dialCandidateRoutePreference(rawIP string) RoutePreference {
	return driver.InterfacePreference(driver.RouteInterface(rawIP))
}

// routeInterfaceForIP asks the kernel which source address it would use for a
// UDP route to rawIP, then maps that source back to an interface. DialUDP does
// not send a packet; this avoids interface-name assumptions.
func routeInterfaceForIP(rawIP string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(rawIP))
	if err != nil {
		return ""
	}
	if addr.Zone() != "" {
		return addr.Zone()
	}
	remote := &net.UDPAddr{IP: net.ParseIP(addr.String()), Port: 9}
	conn, err := net.DialUDP("udp", nil, remote)
	if err != nil {
		return ""
	}
	localIP := conn.LocalAddr().(*net.UDPAddr).IP
	_ = conn.Close()

	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for i := range ifaces {
		addrs, err := ifaces[i].Addrs()
		if err != nil {
			continue
		}
		for _, candidate := range addrs {
			ip, _, err := net.ParseCIDR(candidate.String())
			if err == nil && ip.Equal(localIP) {
				return ifaces[i].Name
			}
		}
	}
	return ""
}

func (driver *Dialer) cachedRoutePreference(interfaceName, ip string) RoutePreference {
	// A legacy/connect-minted cache row may not know which interface observed
	// it. Preserve that fast path; only positive discovery metadata that names a
	// Wi-Fi interface is enough to pay for fresh multi-address resolution.
	if routedInterface := driver.RouteInterface(ip); routedInterface != "" && interfaceName != "" && routedInterface != interfaceName {
		// Discovery metadata and the kernel route must describe the same path.
		// Old Darwin discovery could label an answer en7 while globally resolving
		// its IP to en0; trusting that row forever pinned deploys to Wi-Fi.
		if driver.InterfacePreference(interfaceName) != RouteWired || driver.InterfacePreference(routedInterface) != RouteWired {
			return RouteWireless
		}
	}
	return driver.InterfacePreference(interfaceName)
}

// routesAtLeastAsWell reports whether this host's path to a ranks no worse
// than its path to b, so a device's cable never displaces a better route.
func (driver *Dialer) routesAtLeastAsWell(a, b string) bool {
	return driver.CandidatePreference(a) >= driver.CandidatePreference(b)
}

// liveCable returns the first of a device's advertised cable addresses that is
// on one of this host's subnets, routes at least as well as current, and
// answers mDNS as host; "" when none does. A subnet match proves neither a path
// nor the device, so a cable never goes first without that answer.
func (driver *Dialer) liveCable(ctx context.Context, wired []string, current, host string) string {
	for _, cable := range wired {
		if cable != current && driver.AddrOnLink(cable) && driver.routesAtLeastAsWell(cable, current) && driver.askCable(ctx, cable, host) {
			return cable
		}
	}
	return ""
}

// AnsweringCables returns the cables in wired that resolved does not hold but
// that answer mDNS as host.
func (driver *Dialer) AnsweringCables(ctx context.Context, host string, wired, resolved []string) []string {
	var asked, out []string
	for _, cable := range wired {
		if slices.Contains(resolved, cable) || slices.Contains(asked, cable) {
			continue
		}
		asked = append(asked, cable)
		if driver.AddrOnLink(cable) && driver.askCable(ctx, cable, host) {
			out = append(out, cable)
		}
	}
	return out
}

// askCable reports whether cable answers mDNS as host. A silent one leaves
// host's cached record, so later connects stop waiting on it; discovery adds
// it back once it answers.
func (driver *Dialer) askCable(ctx context.Context, cable, host string) bool {
	if driver.CableAnswers(ctx, cable, host) {
		return true
	}
	if ctx.Err() == nil {
		driver.forgetCable(host, cable)
	}
	return false
}

// forgetCable drops cable from host's cached record, keeping the entry's age.
func (driver *Dialer) forgetCable(host, cable string) {
	cache, err := driver.LoadCache()
	if err != nil || cache == nil {
		return
	}
	e, ok := CachedDeviceEntry(cache, host)
	if !ok || !slices.Contains(e.WiredAddresses, cable) {
		return
	}
	e.WiredAddresses = slices.DeleteFunc(slices.Clone(e.WiredAddresses), func(a string) bool { return a == cable })
	cache.ReplacePreservingAccess(e, e.LastSeen)
	_ = cache.Flush(time.Now())
}

// PreferLiveCable points a cached entry at a live cable. A cached link-local
// address is a direct USB link and stays.
func (driver *Dialer) PreferLiveCable(ctx context.Context, e discoverycache.Entry) discoverycache.Entry {
	ip := net.ParseIP(stripZone(e.IP))
	if ip == nil || ip.IsLinkLocalUnicast() || slices.Contains(e.WiredAddresses, e.IP) {
		return e
	}
	if cable := driver.liveCable(ctx, e.WiredAddresses, e.IP, e.Hostname); cable != "" {
		e.IP = cable
	}
	return e
}

// PreferCableCandidate makes a discovered device's live cable its primary
// address; the address it was found at stays in the walk. A USB link keeps its
// own ordering.
func (driver *Dialer) PreferCableCandidate(ctx context.Context, dev models.LANDevice) models.LANDevice {
	if dev.USB != "" || slices.Contains(dev.WiredAddresses, dev.IPAddress) {
		return dev
	}
	if cable := driver.liveCable(ctx, dev.WiredAddresses, dev.IPAddress, dev.Hostname); cable != "" {
		dev.Addresses = append([]string{dev.IPAddress}, dev.Addresses...)
		dev.IPAddress = cable
	}
	return dev
}

func (driver *Dialer) ShouldUseCachedDeviceAddress(interfaceName, ip string) bool {
	return strings.TrimSpace(ip) != "" && driver.cachedRoutePreference(interfaceName, ip) != RouteWireless
}

// preferWiredDialCandidates stably promotes addresses routed over a wired
// interface of this host, then, among equally routed ones, the device's own
// cable addresses (deviceWired). Otherwise resolver order is kept, and every
// address remains in the exhaustive authenticated walk.
func (driver *Dialer) preferWiredDialCandidates(candidates, deviceWired []string) []string {
	ordered := append([]string(nil), candidates...)
	preferences := make(map[string]RoutePreference, len(ordered))
	for _, candidate := range ordered {
		preferences[candidate] = driver.CandidatePreference(candidate)
	}
	cable := func(candidate string) bool { return slices.Contains(deviceWired, stripZone(candidate)) }
	sort.SliceStable(ordered, func(i, j int) bool {
		if pi, pj := preferences[ordered[i]], preferences[ordered[j]]; pi != pj {
			return pi > pj
		}
		return cable(ordered[i]) && !cable(ordered[j])
	})
	return ordered
}
