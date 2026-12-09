//go:build !linux

package usbgadget

import (
	"errors"
	"net"
)

func ObserveIngress(l net.Listener) net.Listener { return l }

func EnrollmentDialer(net.Addr, *net.TCPAddr) (*net.Dialer, error) {
	return nil, errors.New("this device does not expose a USB Ethernet gadget")
}
