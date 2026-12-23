package meshcatalog

import (
	"crypto/sha256"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/miekg/dns"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

type LANPublication struct {
	Service PublishSpec
	Bind    string
	Expires time.Time
}

func (b *LANBrowser) Publish(key string, publication LANPublication) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if publication.Expires.IsZero() {
		delete(b.publications, key)
		return
	}
	if b.publications == nil {
		b.publications = make(map[string]LANPublication)
	}
	b.publications[key] = publication
}

func matchesLANBind(bind netip.Addr, iface localmesh.PhysicalLANInterface) bool {
	ip, ok := netip.AddrFromSlice(iface.IP)
	if !ok {
		return false
	}
	ip = ip.Unmap()
	if bind.IsUnspecified() {
		return bind.Is6() || ip.Is4()
	}
	return bind.WithZone("") == ip && (bind.Zone() == "" ||
		bind.Zone() == iface.Name || bind.Zone() == strconv.Itoa(iface.Index))
}

func (b *LANBrowser) publicationRecords(iface localmesh.PhysicalLANInterface, now time.Time, addresses ...localmesh.PhysicalLANInterface) []dns.RR {
	if len(addresses) == 0 {
		addresses = []localmesh.PhysicalLANInterface{iface}
	}
	identity := iface.HardwareAddr.String()
	if identity == "" {
		identity = addresses[0].IP.String()
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	var keys []string
	for key := range b.publications {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var records []dns.RR
	for _, key := range keys {
		pub := b.publications[key]
		bind, err := appconfig.HostBindAddress(pub.Bind)
		if err != nil || !matchesLANBind(bind, iface) {
			continue
		}
		remaining := pub.Expires.Sub(now)
		if remaining < time.Second {
			continue
		}
		spec := pub.Service
		typ := spec.Type + ".local."
		id := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%d/%s", key, iface.Name, iface.Index, identity))))[:16]
		instance := truncateLabel(spec.Instance, 46) + "-" + id
		owner := escapeDNSLabel(instance) + "." + typ
		host := "wendy-" + id + ".local."
		ttl := uint32(min(remaining/time.Second, 120))
		header := func(name string, rtype uint16) dns.RR_Header {
			return dns.RR_Header{Name: name, Rrtype: rtype, Class: dns.ClassINET, Ttl: ttl}
		}
		txt := spec.TXT
		if len(txt) == 0 {
			txt = []string{""}
		}
		records = append(records,
			&dns.PTR{Hdr: header(typ, dns.TypePTR), Ptr: owner},
			&dns.SRV{Hdr: header(owner, dns.TypeSRV), Port: spec.HostPort, Target: host},
			&dns.TXT{Hdr: header(owner, dns.TypeTXT), Txt: txt})
		for _, address := range addresses {
			if !matchesLANBind(bind, address) {
				continue
			}
			if v4 := address.IP.To4(); v4 != nil {
				records = append(records, &dns.A{Hdr: header(host, dns.TypeA), A: v4})
			} else {
				records = append(records, &dns.AAAA{Hdr: header(host, dns.TypeAAAA), AAAA: address.IP})
			}
		}
	}
	return records
}
