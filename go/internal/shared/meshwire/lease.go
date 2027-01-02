// Package meshwire shares gateway lease addresses and packet framing between agents and VPN clients.
package meshwire

import "net/netip"

// Leases belong to a gateway control connection, not to a truncated identity.
// Neither pool is advertised in Babel. The second ULA is private tunnel
// plumbing, deliberately outside the device identity /48. Separate gateways
// may reuse these addresses because a borrower uses only one gateway at once.
const IPv4Pool = "10.88.0.0/16"
const IPv6Pool = "fd2b:677a:9d11::/112"

type Slot uint16

func (slot Slot) Address4() netip.Addr {
	return netip.AddrFrom4([4]byte{10, 88, byte(slot >> 8), byte(slot)})
}

func (slot Slot) Address6() netip.Addr {
	b := netip.MustParsePrefix(IPv6Pool).Addr().As16()
	b[14], b[15] = byte(slot>>8), byte(slot)
	return netip.AddrFrom16(b)
}

func (slot Slot) Valid() bool { return slot != 0 && slot != 65535 }

// InternetConfig describes addresses assigned by an authenticated gateway.
// MTU reserves the 40-byte outer IPv6 header within the mesh's 1320-byte MTU.
type InternetConfig struct {
	Address4 string `json:"address4"`
	Address6 string `json:"address6,omitempty"`
	MTU      int    `json:"mtu"`
}

func (c InternetConfig) Valid() bool {
	a, err := netip.ParseAddr(c.Address4)
	if err != nil || !netip.MustParsePrefix(IPv4Pool).Contains(a) || c.MTU != 1280 {
		return false
	}
	bytes := a.As4()
	lease := Slot(uint16(bytes[2])<<8 | uint16(bytes[3]))
	return lease.Valid() && (c.Address6 == "" || c.Address6 == lease.Address6().String())
}
