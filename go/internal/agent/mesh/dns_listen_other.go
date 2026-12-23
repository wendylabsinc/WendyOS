//go:build !linux

package mesh

import (
	"fmt"
	"net"
	"strconv"
)

// listenGateway has no device to bind to off Linux, where the agent runs no
// app bridges; see the Linux implementation.
func listenGateway(gatewayIP string, port int) (net.PacketConn, error) {
	return net.ListenPacket("udp", net.JoinHostPort(gatewayIP, strconv.Itoa(port)))
}

func (s *DNSServer) StartInternetDNS(path, gateway string) (func(), error) {
	return nil, fmt.Errorf("namespace DNS requires Linux")
}
