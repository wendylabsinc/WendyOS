//go:build !linux && !darwin

package localmesh

import "net"

func tcpInterfaceCarrier(*net.TCPAddr) string { return "tcp" }
