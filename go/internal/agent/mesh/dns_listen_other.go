//go:build !linux

package mesh

import (
	"net"
	"strconv"
)

// listenGateway has no device to bind to off Linux, where the agent runs no
// app bridges; see the Linux implementation.
func listenGateway(gatewayIP string, port int) (net.PacketConn, error) {
	return net.ListenPacket("udp", net.JoinHostPort(gatewayIP, strconv.Itoa(port)))
}
