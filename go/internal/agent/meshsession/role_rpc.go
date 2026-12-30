package meshsession

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// One WMR1 session carries one request (method and length as big-endian
// uint16s, then protobuf) and length-prefixed replies. The client cancels by
// closing. It shares TLS with WAS1 but has neither a port nor app privileges.
const roleRPCMagic = "WMR1"
const MaxRoleRequest = 128

type roleRPCHandler func(context.Context, meshid.Device, uint16, net.Conn)

// SetRoleRPC installs the typed RPC dispatcher only on the mesh listener.
// Cloud app listeners have neither a dispatcher nor a mesh route source.
func (s *Server) SetRoleRPC(handler func(context.Context, meshid.Device, uint16, net.Conn)) {
	if handler == nil {
		s.roleRPC.Store(nil)
		return
	}
	h := roleRPCHandler(handler)
	s.roleRPC.Store(&h)
}

func (s *Server) serveRoleRPC(ctx context.Context, c *tlsRecordConn, method uint16) {
	handler, source := s.roleRPC.Load(), s.routes.Load()
	state := c.ConnectionState()
	remote, ok := c.RemoteAddr().(*net.TCPAddr)
	if !ok || handler == nil || source == nil || method == 0 || len(state.PeerCertificates) == 0 {
		return
	}
	peer, err := meshid.DeviceFromCert(state.PeerCertificates[0])
	if err != nil || peer.MeshAddress() != remote.AddrPort().Addr() {
		return
	}
	valid := func() bool {
		v := (*source)()
		return s.routes.Load() == source && s.roleRPC.Load() == handler && v.Self == s.credentials.Device && v.HasLiteEndpoint(peer, TLSPort)
	}
	if !valid() {
		return
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(run, func() { abortTLSConnection(c.Conn) })
	defer stop()
	go watchRoleRoute(run, valid, cancel)
	(*handler)(run, peer, method, c)
}

// Retire idle subscriptions even if the peer never sends another byte.
func watchRoleRoute(ctx context.Context, valid func() bool, cancel context.CancelFunc) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if !valid() {
				cancel()
				return
			}
		}
	}
}

// WithLiteRoleRPC calls receive on an authenticated, deadline-bound channel.
// No retries on fallback addresses or other carriers occur after a refusal.
func WithLiteRoleRPC(ctx context.Context, node *localmesh.Node, peer meshid.Device, method uint16, request []byte, receive func(net.Conn) error) error {
	if node == nil || node.Credentials == nil || method == 0 || len(request) > MaxRoleRequest || receive == nil {
		return ErrDenied
	}
	self := node.Credentials.Device
	valid := func() bool { return node.HasLiteEndpoint(peer, TLSPort) }
	if !valid() {
		return ErrNoRoute
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	go watchRoleRoute(run, valid, cancel)
	dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IP(self.MeshAddress().AsSlice())}}
	address := netip.AddrPortFrom(peer.MeshAddress(), TLSPort)
	conn, err := dialTLSChannel(run, node.Credentials, peer, address, dialer.DialContext, func(secure *tls.Conn) error {
		if !valid() {
			return ErrNoRoute
		}
		packet := binary.BigEndian.AppendUint16([]byte(roleRPCMagic), method)
		packet = binary.BigEndian.AppendUint16(packet, uint16(len(request)))
		packet = append(packet, request...)
		n, err := secure.Write(packet)
		if err == nil && n != len(packet) {
			return io.ErrShortWrite
		}
		return err
	})
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(run, func() { abortTLSConnection(conn.Conn) })
	defer stop()
	if deadline, ok := run.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return err
		}
	}
	return receive(&roleReplyConn{Conn: conn, ctx: run, valid: valid})
}

// The periodic route check releases quiet sessions. It cannot by itself
// authorize a reply that was in flight while the endpoint was withdrawn.
// Check after each blocking read, including a read satisfied by TLS buffers.
type roleReplyConn struct {
	net.Conn
	ctx   context.Context
	valid func() bool
}

func (c *roleReplyConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		if cause := c.ctx.Err(); cause != nil {
			return 0, cause
		}
		if !c.valid() {
			return 0, ErrNoRoute
		}
	}
	return n, err
}
