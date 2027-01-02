//go:build !js

package cloudenroll

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/linklocal"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollmentproxy"
)

// StartUSBProxy limits the listener to the exact link-local address and peer
// observed on the enrollment connection. It accepts CONNECT only to the
// deployment's ACME and EST authorities and leaves TLS end to end.
func StartUSBProxy(ctx context.Context, local, device *net.TCPAddr, directory string, port uint16) (*net.TCPAddr, error) {
	if local == nil || device == nil || !local.IP.IsLinkLocalUnicast() || !device.IP.IsLinkLocalUnicast() {
		return nil, fmt.Errorf("offline enrollment requires a link-local USB Ethernet connection")
	}
	ip, _ := netip.AddrFromSlice(device.IP)
	allowed, err := enrollmentproxy.Authorities(directory)
	if err != nil {
		return nil, err
	}
	iface, err := usbProxyInterface(local, device)
	if err != nil {
		return nil, err
	}
	bind := &net.TCPAddr{IP: local.IP, Port: int(port)}
	var listener net.Listener
	if local.IP.To4() != nil {
		listener, err = linklocal.ListenIPv4OnInterface(ctx, *iface, bind.String())
	} else {
		bind.Zone = strconv.Itoa(iface.Index)
		listener, err = net.ListenTCP("tcp6", bind)
	}
	if err != nil {
		return nil, fmt.Errorf("starting the USB enrollment proxy on %s: %w", bind, err)
	}
	proxy := &enrollmentCONNECTProxy{
		ctx: ctx, peer: ip.Unmap(), allowed: allowed, slots: make(chan struct{}, 8),
		dial: (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
	}
	proxy.serve(listener)
	return listener.Addr().(*net.TCPAddr), nil
}

func usbProxyInterface(local, device *net.TCPAddr) (*net.Interface, error) {
	var selected *net.Interface
	for _, candidate := range discovery.USBDirectCandidates() {
		iface, err := net.InterfaceByName(candidate.Interface)
		if err != nil {
			continue
		}
		index := strconv.Itoa(iface.Index)
		matches := func(zone string) bool {
			return zone == "" || zone == candidate.Zone || zone == candidate.Interface || zone == index
		}
		if !matches(local.Zone) || !matches(device.Zone) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			assigned, ok := addr.(*net.IPNet)
			if !ok || !assigned.IP.Equal(local.IP) {
				continue
			}
			if selected != nil {
				return nil, fmt.Errorf("multiple USB interfaces own %s; select the device's scoped IPv6 address", local.IP)
			}
			selected = iface
			break
		}
	}
	if selected == nil {
		return nil, fmt.Errorf("the enrollment connection is not on a Wendy USB Ethernet interface")
	}
	return selected, nil
}

type enrollmentCONNECTProxy struct {
	ctx     context.Context
	peer    netip.Addr
	allowed map[string]string
	slots   chan struct{}
	dial    func(context.Context, string, string) (net.Conn, error)
}

func (p *enrollmentCONNECTProxy) serve(listener net.Listener) {
	server := &http.Server{
		Handler: p, ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 4096,
	}
	context.AfterFunc(p.ctx, func() {
		_ = server.Close()
		_ = listener.Close()
	})
	go func() { _ = server.Serve(listener) }()
}

func (p *enrollmentCONNECTProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	remote, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || remote.Addr().WithZone("").Unmap() != p.peer {
		http.Error(w, "USB peer required", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodConnect {
		http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
		return
	}
	destination, ok := p.allowed[strings.ToLower(r.RequestURI)]
	if !ok || !strings.EqualFold(r.Host, r.RequestURI) || r.ContentLength > 0 || len(r.TransferEncoding) != 0 {
		http.Error(w, "PKI destination required", http.StatusForbidden)
		return
	}
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	default:
		http.Error(w, "enrollment proxy busy", http.StatusServiceUnavailable)
		return
	}
	upstream, err := p.dial(p.ctx, "tcp", destination)
	if err != nil {
		http.Error(w, "PKI connection failed", http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	client, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	stop := context.AfterFunc(p.ctx, func() {
		_ = client.Close()
		_ = upstream.Close()
	})
	defer stop()
	if _, err := rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil || rw.Flush() != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(upstream, rw.Reader)
		if tcp, ok := upstream.(interface{ CloseWrite() error }); ok {
			_ = tcp.CloseWrite()
		}
		close(done)
	}()
	_, _ = io.Copy(client, upstream)
	_ = client.Close()
	_ = upstream.Close()
	<-done
}
