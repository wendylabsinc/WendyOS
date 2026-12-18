//go:build linux

package localmesh

import "net"

// ScanPhysicalLANInterfaces shares carrier discovery's device and managed
// Wi-Fi policy with local DNS-SD browsing.
func ScanPhysicalLANInterfaces(ethernet, wifi bool) ([]PhysicalLANInterface, error) {
	observed, err := scanLANAddresses(ethernet, wifi, true)
	if err != nil {
		return nil, err
	}
	result := make([]PhysicalLANInterface, 0, len(observed.interfaces))
	for _, iface := range observed.interfaces {
		result = append(result, PhysicalLANInterface{Name: iface.iface.Name, Index: iface.iface.Index, Cost: iface.cost,
			HardwareAddr: append(net.HardwareAddr(nil), iface.iface.HardwareAddr...),
			IP:           append(net.IP(nil), iface.ip...), Net: &net.IPNet{IP: append(net.IP(nil), iface.net.IP...), Mask: append(net.IPMask(nil), iface.net.Mask...)}})
	}
	return result, nil
}
