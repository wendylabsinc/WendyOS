//go:build linux

package meshcatalog

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/miekg/dns"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

type lanVIPGrant struct {
	address netip.Addr
	close   func()
}

var lanVIPPool = struct {
	sync.Mutex
	next uint16
	used map[uint16]time.Time
}{next: uint16(rand.Uint32()), used: make(map[uint16]time.Time)}

// Keep withdrawn addresses unassigned until cached answers could have expired.
// Active addresses use a zero deadline.
func reserveLANVIP(now time.Time) (netip.Addr, func()) {
	lanVIPPool.Lock()
	defer lanVIPPool.Unlock()
	for range 65536 {
		lanVIPPool.next++
		index := lanVIPPool.next
		if index == 0 || index == 65535 {
			continue
		}
		if until, used := lanVIPPool.used[index]; used && (until.IsZero() || until.After(now)) {
			continue
		}
		lanVIPPool.used[index] = time.Time{}
		return netip.AddrFrom4([4]byte{198, 19, byte(index >> 8), byte(index)}), func() {
			lanVIPPool.Lock()
			defer lanVIPPool.Unlock()
			lanVIPPool.used[index] = time.Now().Add(MaxLease)
		}
	}
	return netip.Addr{}, nil
}

// NewLANVIPProjector installs each discovered host endpoint as a listener
// inside the app namespace. Outbound sockets are pinned to the observed LAN.
func NewLANVIPProjector(path string, logger func(error)) (func([]LANService) []dns.RR, func(), error) {
	namespace, err := ns.GetNS(path)
	if err != nil {
		return nil, nil, err
	}
	grants := make(map[string]lanVIPGrant)
	sync := func(services []LANService) []dns.RR {
		now := time.Now()
		seen := make(map[string]bool)
		var records []dns.RR
		for _, service := range services {
			if !service.Expires.After(now) {
				continue
			}
			key := fmt.Sprintf("%d/%s/%s/%s/%s/%d", service.Interface.Index, service.Interface.Name, service.Interface.IP, service.Address, service.Protocol, service.Port)
			grant, live := grants[key]
			if !live {
				if len(grants) >= 256 {
					continue
				}
				vip, release := reserveLANVIP(now)
				if release == nil {
					continue
				}
				close, err := openLANVIP(namespace, vip, service)
				if err != nil {
					release()
					if logger != nil {
						logger(err)
					}
					continue
				}
				grant = lanVIPGrant{address: vip, close: func() { close(); release() }}
				grants[key] = grant
			}
			seen[key] = true
			records = append(records, projectLANVIP(service, grant.address)...)
		}
		for key, grant := range grants {
			if !seen[key] {
				grant.close()
				delete(grants, key)
			}
		}
		return records
	}
	return sync, func() { sync(nil); _ = namespace.Close() }, nil
}

func openLANVIP(namespace ns.NetNS, vip netip.Addr, service LANService) (func(), error) {
	local := func(action string) error {
		return namespace.Do(func(ns.NetNS) error {
			out, err := exec.Command("ip", "address", action, vip.String()+"/32", "dev", "lo").CombinedOutput()
			if err != nil {
				return fmt.Errorf("configure host service VIP: %w (%s)", err, out)
			}
			return nil
		})
	}
	if err := local("add"); err != nil {
		return nil, err
	}
	port := strconv.Itoa(int(service.Port))
	dialer := net.Dialer{Timeout: 5 * time.Second, Control: func(_, _ string, conn syscall.RawConn) error {
		var bindErr error
		err := conn.Control(func(fd uintptr) {
			bindErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, service.Interface.Name)
		})
		if err != nil {
			return err
		}
		return bindErr
	}}
	family := "4"
	if service.Address.To4() == nil {
		family = "6"
	}
	var localZone string
	if family == "6" && service.Interface.IP.IsLinkLocalUnicast() {
		localZone = strconv.Itoa(service.Interface.Index)
	}
	target := service.Address.String()
	if family == "6" && service.Address.IsLinkLocalUnicast() {
		target += "%" + strconv.Itoa(service.Interface.Index)
	}
	if service.Protocol == "udp" {
		dialer.LocalAddr = &net.UDPAddr{IP: service.Interface.IP, Zone: localZone}
	} else {
		dialer.LocalAddr = &net.TCPAddr{IP: service.Interface.IP, Zone: localZone}
	}
	close, err := OpenEndpoint(service.Protocol, net.JoinHostPort(vip.String(), port), namespace, func(ctx context.Context) (net.Conn, error) {
		iface, err := net.InterfaceByIndex(service.Interface.Index)
		if err != nil || iface.Name != service.Interface.Name {
			return nil, fmt.Errorf("host service interface changed")
		}
		routes, err := netlink.RouteGetWithOptions(service.Address, &netlink.RouteGetOptions{
			OifIndex: iface.Index, SrcAddr: service.Interface.IP,
		})
		if err != nil || len(routes) != 1 || routes[0].LinkIndex != iface.Index || routes[0].Gw != nil {
			return nil, fmt.Errorf("host service no longer has an on-link route")
		}
		return dialer.DialContext(ctx, service.Protocol+family, net.JoinHostPort(target, port))
	})
	if err != nil {
		_ = local("del")
		return nil, err
	}
	return func() { close(); _ = local("del") }, nil
}

func projectLANVIP(service LANService, vip netip.Addr) []dns.RR {
	host := "host-" + vip.String() + ".wendy.local."
	var records []dns.RR
	for _, rr := range service.Records {
		switch record := dns.Copy(rr).(type) {
		case *dns.SRV:
			record.Target = host
			records = append(records, record)
		case *dns.A, *dns.AAAA:
			header := *record.Header()
			header.Name = host
			header.Rrtype = dns.TypeA
			records = append(records, &dns.A{Hdr: header, A: net.IP(vip.AsSlice())})
		case *dns.TXT:
			record.Txt = projectedTXT(projectedService{source: "host", record: Record{TXT: record.Txt}})
			records = append(records, record)
		case *dns.PTR:
			records = append(records, record)
		}
	}
	return records
}
