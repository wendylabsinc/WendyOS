package meshcatalog

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/miekg/dns"
	"github.com/wendylabsinc/wendy/go/internal/agent/mesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// BrowsePolicy is evaluated separately for each requesting app and record.
// Returning false hides the record from that app's mDNS projection. The
// publisher's service type authorization is a separate admission check.
type BrowsePolicy func(requesterAppID string, record Record) bool

type projectedService struct {
	record Record
	source string
}

// projectDNS renders DNS-SD for an isolated app bridge. SRV points to the
// origin's Wendy VIP. The destination agent authorizes the port, and the TTL
// is bounded by the receiver's remaining admitted lease.
func projectDNS(services []projectedService, requesterAppID string, policy BrowsePolicy, vips *mesh.VIPTable, now time.Time) ([]dns.RR, error) {
	if appconfig.ValidateAppID(requesterAppID) != nil || policy == nil || vips == nil {
		return nil, errors.New("invalid DNS-SD projection scope")
	}
	out := make([]dns.RR, 0, len(services)*4)
	hostAddresses := make(map[string]*dns.A)
	for _, service := range services {
		r := service.record
		if r.Withdraw || IsGatewayOffer(r) || !policy(requesterAppID, r) {
			continue
		}
		if err := r.Validate(now); err != nil {
			if errors.Is(err, ErrExpired) {
				continue
			}
			return nil, err
		}
		// Use the caller's clock, not wall clock, so a clock-snapshot test and
		// expiry check agree. A subsecond lease cannot support a positive TTL.
		remaining := r.LeaseRemaining(now)
		if remaining < time.Second {
			continue
		}
		ttl := uint32(remaining / time.Second)
		if ttl > 120 {
			ttl = 120
		}
		// The projection pins the origin's VIP in the shared mesh table, the
		// same table the mesh resolver answers from. Exhaustion is an error,
		// not a silent fallback to a routable-but-unauthorized source IP.
		owner, err := meshid.DeviceFromPrincipal(r.Key.Device)
		if err != nil {
			return nil, err
		}
		vip, err := vips.Allocate(owner)
		if err != nil {
			return nil, err
		}
		serviceName := r.Type + ".local."
		instanceName := projectedInstanceName(r)
		hostName := projectedHostName(r)
		header := func(name string, rrtype uint16) dns.RR_Header {
			return dns.RR_Header{Name: name, Rrtype: rrtype, Class: dns.ClassINET, Ttl: ttl}
		}
		out = append(out,
			&dns.PTR{Hdr: header(serviceName, dns.TypePTR), Ptr: instanceName},
			&dns.SRV{Hdr: header(instanceName, dns.TypeSRV), Priority: 0, Weight: 0,
				Port: r.HostPort, Target: hostName},
			&dns.TXT{Hdr: header(instanceName, dns.TypeTXT), Txt: projectedTXT(service)},
		)
		// Several services on one origin share one VIP. Emit a single address
		// record with the longest still-valid lease, so removing one service
		// cannot withdraw the address needed by its siblings.
		if address := hostAddresses[hostName]; address != nil {
			if ttl > address.Hdr.Ttl {
				address.Hdr.Ttl = ttl
			}
		} else {
			address := &dns.A{Hdr: header(hostName, dns.TypeA), A: net.IP(vip.AsSlice())}
			hostAddresses[hostName] = address
			out = append(out, address)
		}
	}
	return out, nil
}

const discoverySourceTXTKey = "wendy-source"

func projectedTXT(service projectedService) []string {
	text := make([]string, 0, len(service.record.TXT)+1)
	text = append(text, discoverySourceTXTKey+"="+service.source)
	for _, entry := range service.record.TXT {
		if !isDiscoverySourceTXT(entry) {
			text = append(text, entry)
		}
	}
	return text
}

func isDiscoverySourceTXT(entry string) bool {
	key, _, _ := strings.Cut(entry, "=")
	if strings.ContainsRune(key, '\\') {
		// miekg/dns interprets escapes when packing TXT. Compare the key
		// the receiver will see, including escaped spelling or separators.
		rr := &dns.TXT{
			Hdr: dns.RR_Header{Name: ".", Rrtype: dns.TypeTXT, Class: dns.ClassINET},
			Txt: []string{entry},
		}
		var wire [512]byte
		n, err := dns.PackRR(rr, wire[:], 0, nil, false)
		if err != nil {
			return false
		}
		decoded, _, err := dns.UnpackRR(wire[:n], 0)
		if err != nil {
			return false
		}
		key, _, _ = strings.Cut(decoded.(*dns.TXT).Txt[0], "=")
	}
	return strings.EqualFold(key, discoverySourceTXTKey)
}

func projectedInstanceName(r Record) string {
	return escapeDNSLabel(projectedInstance(r)) + "." + r.Type + ".local."
}

func projectedHostName(r Record) string {
	owner, _ := meshid.DeviceFromPrincipal(r.Key.Device)
	return fmt.Sprintf("device-%s.mesh.local.", owner.UUID())
}

func projectedInstance(r Record) string {
	// Identically configured apps on different devices must have independent
	// SRV/TXT RRsets even when their UUID prefixes match. Bind the display
	// suffix to the complete stable owner key, not a truncated UUID prefix.
	h := sha256.Sum256([]byte(r.Key.Mesh + "\x00" + r.Key.Device + "\x00" + r.Key.AppID + "\x00" + r.Key.ServiceID))
	suffix := "-" + hex.EncodeToString(h[:16])
	return truncateLabel(strings.TrimSpace(r.Instance), 63-len(suffix)) + suffix
}

func truncateLabel(name string, maxBytes int) string {
	if len(name) > maxBytes {
		name = name[:maxBytes]
		for !utf8.ValidString(name) {
			name = name[:len(name)-1]
		}
	}
	return name
}

func escapeDNSLabel(label string) string {
	var b strings.Builder
	for _, c := range []byte(label) {
		switch c {
		case '.', '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}
