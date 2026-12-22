package meshsharing

import (
	"errors"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshwire"
	"net/netip"

	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

const leaseIPv4Pool = meshwire.IPv4Pool
const leaseIPv6Pool = meshwire.IPv6Pool

type tunnelLease struct {
	Slot       uint16 `json:"slot"`
	IPv6       bool   `json:"ipv6"`
	generation uint64
}

func (l tunnelLease) address4() netip.Addr { return meshwire.Slot(l.Slot).Address4() }
func (l tunnelLease) address6() netip.Addr { return meshwire.Slot(l.Slot).Address6() }
func (l tunnelLease) valid() bool          { return meshwire.Slot(l.Slot).Valid() }

// The caller serializes allocation and releases only after its tunnel and
// conntrack state have been removed. A failed cleanup keeps the slot reserved.
type leasePool struct {
	used       map[uint16]leaseAllocation
	next       uint16
	generation uint64
}

type leaseAllocation struct {
	device     meshid.Device
	generation uint64
}

func (p *leasePool) allocate(device meshid.Device) (tunnelLease, error) {
	if p.used == nil {
		p.used = make(map[uint16]leaseAllocation)
	}
	for _, owner := range p.used {
		if owner.device == device {
			return tunnelLease{}, errors.New("device already has a gateway lease")
		}
	}
	for range 65534 {
		p.next++
		if p.next == 0 || p.next == 65535 {
			p.next = 1
		}
		if _, occupied := p.used[p.next]; !occupied {
			p.generation++
			p.used[p.next] = leaseAllocation{device, p.generation}
			return tunnelLease{Slot: p.next, generation: p.generation}, nil
		}
	}
	return tunnelLease{}, errors.New("gateway tunnel address pool exhausted")
}

func (p *leasePool) release(device meshid.Device, lease tunnelLease) {
	if p.used[lease.Slot] == (leaseAllocation{device, lease.generation}) {
		delete(p.used, lease.Slot)
	}
}
