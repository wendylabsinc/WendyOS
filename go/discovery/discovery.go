// Package discovery finds local agent addresses without consulting a CLI
// profile. An advertisement does not authenticate a device.
package discovery

import (
	"context"
	"net/netip"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	local "github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// Device pairs a local sighting with eligible mTLS addresses. Use the
// addresses with deviceclient.Client.AgentPreferLocal and a trusted asset ID.
// The addresses are hints and never replace Cloud's enrollment binding.
type Device struct {
	ID, Name, Transport string
	Addresses           []netip.AddrPort
}

// Nearby listens for agent advertisements for the whole window so a delayed
// conflicting name is observable. It returns no cached rows or serial devices.
// USB networking is included. For USB without multicast, use USBAddresses.
func Nearby(ctx context.Context, window time.Duration) ([]Device, error) {
	failures := make(chan error, 1)
	rows, err := local.CollectLANUntilTimeout(ctx, local.StreamOptions{OnBackendError: func(e error) {
		select {
		case failures <- e:
		default:
		}
	}}, window)
	if err != nil {
		return nil, err
	}
	devices := project(rows)
	select {
	case e := <-failures:
		return devices, e
	default:
		return devices, nil
	}
}

func project(rows []models.LANDevice) []Device {
	var devices []Device
	for _, row := range rows {
		if row.WendyLite || row.Mesh {
			continue
		}
		target := local.LANTarget(row)
		d := Device{ID: target.ID, Name: target.Name, Transport: target.Transport}
		ip := row.IPAddress
		if target.Transport == "USB" {
			if ep, err := netip.ParseAddrPort(target.Selector); err == nil {
				ip = ep.Addr().String()
			}
		}
		for _, address := range agentroute.Addresses(ip, row.Port, row.NetworkInterface, local.OnLink, agentroute.Interface) {
			if ep, e := netip.ParseAddrPort(address); e == nil {
				d.Addresses = append(d.Addresses, ep)
			}
		}
		if len(d.Addresses) > 0 {
			devices = append(devices, d)
		}
	}
	return devices
}

// USBAddresses returns one scoped default TLS endpoint per USB network adapter.
func USBAddresses() []netip.AddrPort {
	var out []netip.AddrPort
	for _, iface := range local.USBDirectCandidates() {
		if ep, err := netip.ParseAddrPort(iface.HostPort(50052)); err == nil {
			out = append(out, ep)
		}
	}
	return out
}
