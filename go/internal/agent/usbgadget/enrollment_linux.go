package usbgadget

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"
)

const wendyGadget = "/sys/kernel/config/usb_gadget/wendyos_device"

// ObserveIngress preserves the receiving interface of IPv4 link-local setup
// connections in the local address passed to gRPC. IPv6 already has a zone.
func ObserveIngress(l net.Listener) net.Listener { return ingressListener{l} }

type ingressListener struct{ net.Listener }

type ipv4IngressAddr struct {
	*net.TCPAddr
	ifindex int
}

type ingressConn struct {
	*net.TCPConn
	local ipv4IngressAddr
}

func (c *ingressConn) LocalAddr() net.Addr { return &c.local }

func (l ingressListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return conn, nil
	}
	local := tcp.LocalAddr().(*net.TCPAddr)
	if local.IP.To4() == nil || !local.IP.IsLinkLocalUnicast() {
		return conn, nil
	}
	// An unavailable index leaves ordinary RPCs usable. Enrollment requires
	// positive evidence of the incoming interface.
	return &ingressConn{tcp, ipv4IngressAddr{local, incomingIPv4Index(tcp)}}, nil
}

// Linux records inet_iif(skb) in the accepted TCP socket's mc_index.
// IP_PKTOPTIONS returns it as IP_PKTINFO, including for IPv4-mapped sockets.
func incomingIPv4Index(conn *net.TCPConn) int {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0
	}
	var info ipv4.ControlMessage
	if err := raw.Control(func(fd uintptr) {
		if unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_PKTINFO, 1) != nil {
			return
		}
		buf := ipv4.NewControlMessage(ipv4.FlagInterface)
		size := uint32(len(buf))
		_, _, errno := unix.Syscall6(unix.SYS_GETSOCKOPT, fd, unix.IPPROTO_IP, unix.IP_PKTOPTIONS,
			uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0)
		if errno == 0 && size <= uint32(len(buf)) {
			_ = info.Parse(buf[:size])
		}
	}); err != nil {
		return 0
	}
	return info.IfIndex
}

// The instance name in configfs (such as ncm.usb0) is chosen by the setup
// script. Its ifname attribute contains the kernel-assigned network name.
func activeEthernetInterface(gadget, name string) bool {
	udc, err := os.ReadFile(filepath.Join(gadget, "UDC"))
	if err != nil || strings.TrimSpace(string(udc)) == "" {
		return false
	}
	config := filepath.Join(gadget, "configs", "c.1")
	entries, err := os.ReadDir(config)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink == 0 || !(strings.HasPrefix(entry.Name(), "ncm.") || strings.HasPrefix(entry.Name(), "ecm.")) {
			continue
		}
		ifname, err := os.ReadFile(filepath.Join(config, entry.Name(), "ifname"))
		if err == nil && strings.TrimSpace(string(ifname)) == name {
			return true
		}
	}
	return false
}

// EnrollmentDialer admits the incoming gadget link and pins the independent
// proxy connection to the same interface, even with overlapping IPv4 routes.
func EnrollmentDialer(local net.Addr, remote *net.TCPAddr) (*net.Dialer, error) {
	var addr *net.TCPAddr
	var iface *net.Interface
	var err error
	switch a := local.(type) {
	case *ipv4IngressAddr:
		addr = a.TCPAddr
		iface, err = net.InterfaceByIndex(a.ifindex)
	case *net.TCPAddr:
		addr = a
		if addr.IP.To4() != nil || addr.Zone == "" {
			return nil, errors.New("USB ingress interface unavailable")
		}
		if index, parseErr := strconv.Atoi(addr.Zone); parseErr == nil {
			iface, err = net.InterfaceByIndex(index)
		} else {
			iface, err = net.InterfaceByName(addr.Zone)
		}
	default:
		return nil, errors.New("offline enrollment requires a TCP connection")
	}
	if err != nil || !addr.IP.IsLinkLocalUnicast() || !remote.IP.IsLinkLocalUnicast() || !activeEthernetInterface(wendyGadget, iface.Name) {
		return nil, errors.New("offline enrollment must arrive over the active USB gadget")
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return nil, errors.New("cannot inspect the USB gadget addresses")
	}
	if !slices.ContainsFunc(addrs, func(assigned net.Addr) bool {
		ip, ok := assigned.(*net.IPNet)
		return ok && ip.IP.Equal(addr.IP)
	}) {
		return nil, errors.New("offline enrollment must use an address assigned to the USB gadget")
	}
	source := &net.TCPAddr{IP: addr.IP}
	if addr.IP.To4() == nil {
		if remote.Zone != "" && remote.Zone != iface.Name && remote.Zone != strconv.Itoa(iface.Index) {
			return nil, errors.New("USB peer has a different IPv6 scope")
		}
		source.Zone = iface.Name
	}
	control := func(_, _ string, raw syscall.RawConn) error {
		var bindErr error
		if err := raw.Control(func(fd uintptr) {
			bindErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_BINDTOIFINDEX, iface.Index)
		}); err != nil {
			return err
		}
		return bindErr
	}
	return &net.Dialer{LocalAddr: source, Control: control, Timeout: 10 * time.Second}, nil
}
