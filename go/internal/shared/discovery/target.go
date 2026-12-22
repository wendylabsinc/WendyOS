package discovery

import (
	"net"
	"strconv"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// Target is a discovery result. Names, addresses and advertised IDs are
// routing hints only. Require a verified identity when opening an agent.
type Target struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Selector     string `json:"selector"`
	Transport    string `json:"transport"`
	Address      string `json:"address"`
	Lite         bool   `json:"lite"`
	RequiresMTLS bool   `json:"requiresMTLS,omitempty"`
}

func LiteTarget(d models.ExternalDevice) Target {
	address := d.ConnectionInfo["ip"]
	if d.ConnectionType() == "USB" {
		address = d.ConnectionInfo["serialPort"]
	}
	id := d.ID
	principal := certs.DeviceSPIFFEURI(d.ConnectionInfo["tenantId"], d.ConnectionInfo["enrolledDeviceId"])
	if _, err := certs.ParseDevicePrincipal(principal); err == nil {
		id = principal
	}
	return Target{ID: id, Name: d.DisplayName, Selector: d.ID, Transport: d.ConnectionType(), Address: address, Lite: true}
}

func LANTarget(d models.LANDevice) Target {
	host := strings.TrimSuffix(d.Hostname, ".")
	if host == "" {
		host = d.IPAddress
	}
	transport := "LAN"
	if d.USB != "" && d.IPAddress != "" {
		// Preserve the cable endpoint and its IPv6 zone. Resolving the mDNS
		// hostname again can select Wi-Fi even when discovery found USB.
		host = d.IPAddress
		if ip := net.ParseIP(host); ip != nil && ip.To4() == nil && ip.IsLinkLocalUnicast() && d.NetworkInterface != "" {
			host += "%" + d.NetworkInterface
		}
		if d.NetworkInterface != "" && strings.EqualFold(d.OS, "wendyos") {
			host = WellKnownUSBAddr + "%" + d.NetworkInterface
		}
		transport = "USB"
	}
	selector := net.JoinHostPort(host, strconv.Itoa(d.Port))
	if d.WendyLite {
		selector = "wendy-lite:" + d.Hostname
	}
	if d.Mesh {
		selector = d.Hostname
		transport = "Mesh"
	}
	name := d.DisplayName
	if name == "" {
		name = d.Hostname
	}
	id := selector
	if d.PrincipalURI != "" {
		id = d.PrincipalURI
	}
	return Target{ID: id, Name: name, Selector: selector, Transport: transport, Address: d.IPAddress, Lite: d.WendyLite,
		RequiresMTLS: d.IsMTLS && !d.Mesh && !d.WendyLite}
}

// Addresses and transports may change while the enrolled identity stays the same.
func MergeTargets(devices []Target) []Target {
	out := make([]Target, 0, len(devices))
	indices := map[string]int{}
	priority := func(transport string) int {
		switch transport {
		case "Mesh":
			return 3
		case "USB":
			return 2
		default:
			return 1
		}
	}
	for _, device := range devices {
		if i, ok := indices[device.ID]; ok {
			if priority(device.Transport) > priority(out[i].Transport) {
				out[i] = device
			}
			continue
		}
		indices[device.ID] = len(out)
		out = append(out, device)
	}
	return out
}
