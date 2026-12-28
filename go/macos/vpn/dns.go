package vpn

import (
	"net"
	"net/url"
	"strings"

	"github.com/miekg/dns"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshname"
)

const privateDNSZone = meshname.ShortSuffix + "."

func isPrivateDNSName(name string) bool {
	return name == privateDNSZone || strings.HasSuffix(name, "."+privateDNSZone)
}

func AnswerDNS(wire []byte, routes []Route) ([]byte, error) {
	var query dns.Msg
	if err := query.Unpack(wire); err != nil {
		return nil, err
	}
	reply := new(dns.Msg)
	reply.SetReply(&query)
	reply.Authoritative = true
	if query.Response || query.Opcode != dns.OpcodeQuery || len(query.Question) != 1 {
		reply.Rcode = dns.RcodeFormatError
		return reply.Pack()
	}
	q := query.Question[0]
	name := strings.ToLower(dns.Fqdn(q.Name))
	if q.Qclass != dns.ClassINET {
		reply.Rcode = dns.RcodeRefused
		return reply.Pack()
	}
	var address string
	if isPrivateDNSName(name) {
		address = privateDNSAddress(strings.TrimSuffix(name, "."+privateDNSZone), routes)
	} else {
		if !strings.HasSuffix(name, ".mesh.wendy.dev.") && !strings.HasSuffix(name, ".cloud.wendy.dev.") {
			reply.Rcode = dns.RcodeRefused
			return reply.Pack()
		}
		head := strings.TrimSuffix(strings.TrimSuffix(name, ".mesh.wendy.dev."), ".cloud.wendy.dev.")
		if !strings.HasPrefix(head, "device-") || strings.Contains(head, ".") {
			reply.Rcode = dns.RcodeRefused
			reply.Authoritative = false
			return reply.Pack()
		}
		for _, route := range routes {
			if name == dns.Fqdn(route.Host) {
				address = route.Address
				break
			}
		}
	}
	if address == "" {
		reply.Rcode = dns.RcodeNameError
	} else if q.Qtype == dns.TypeA {
		reply.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 30}, A: net.ParseIP(address)}}
	}
	return reply.Pack()
}

func privateDNSAddress(name string, routes []Route) string {
	var match Route
	stableLabel := strings.TrimSuffix(name, ".mesh")
	byID := false
	if id, ok := strings.CutPrefix(stableLabel, "device-"); ok {
		_, err := meshid.ParseDeviceUUID(id)
		byID = err == nil
	}
	for _, route := range routes {
		if byID {
			if label, _, _ := strings.Cut(route.Host, "."); label != stableLabel {
				continue
			}
		} else if label, ok := meshname.ShortDeviceLabel(route.Name); !ok || label != name {
			continue
		}
		if match.Address != "" {
			first, matched := vpnDeviceIdentity(match.Selector)
			next, found := vpnDeviceIdentity(route.Selector)
			if !matched || !found || first != next {
				return ""
			}
			// A dual-routed device keeps its short name on mesh when available.
			if !strings.HasPrefix(route.Selector, "mesh://") {
				continue
			}
		}
		match = route
	}
	return match.Address
}

func vpnDeviceIdentity(selector string) (meshid.Device, bool) {
	var zero meshid.Device
	u, err := url.Parse(selector)
	if err != nil {
		return zero, false
	}
	var tenantID, deviceID string
	switch u.Scheme {
	case "mesh":
		tenantID, deviceID = u.Host, strings.TrimPrefix(u.Path, "/")
	case "cloud":
		parts := strings.Split(u.Path, "/")
		if len(parts) != 5 || parts[1] != "tenant" || parts[3] != "asset" {
			return zero, false
		}
		tenantID, deviceID = parts[2], parts[4]
	default:
		return zero, false
	}
	tenant, err := meshid.ParseTenant(tenantID)
	if err != nil {
		return zero, false
	}
	device, err := meshid.ParseDevice(tenant, deviceID)
	return device, err == nil
}
