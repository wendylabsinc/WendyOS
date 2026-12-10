package localmesh

import "net"

// PhysicalLANInterface is an enabled Ethernet or infrastructure Wi-Fi link.
// It intentionally excludes app bridges and mesh carrier interfaces.
type PhysicalLANInterface struct {
	Name         string
	Index        int
	HardwareAddr net.HardwareAddr
	IP           net.IP
	Net          *net.IPNet
	Cost         uint16
}
