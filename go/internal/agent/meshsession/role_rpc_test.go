package meshsession

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/wendylabsinc/WendyOS/go/babel"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

func roleSnapshot(self, peer meshid.Device) localmesh.NodeSnapshot {
	prefix := netip.PrefixFrom(peer.MeshAddress(), 128)
	origin := localmesh.RouteOrigin{Prefix: prefix, RouterID: 100, Seqno: 2}
	route := babel.Route{Prefix: prefix, RouterID: 100, Seqno: 2, Metric: 128}
	current := origin
	current.Seqno++
	return localmesh.NodeSnapshot{
		Self: self, Routes: []babel.Route{route}, ForwardingRoutes: []babel.Route{route},
		Devices: []localmesh.Manifest{{
			Device: peer.UUID(), Route: &current, Platform: localmesh.PlatformLite,
			AdmittedUntil: time.Now().Add(time.Minute),
			AppEndpoints:  []localmesh.AppEndpoint{{Port: TLSPort, Transport: localmesh.AppTLS}},
		}},
		RouteProofs: map[localmesh.RouteOrigin]localmesh.RouteProof{
			origin:  {Principal: peer.Principal(), Deadline: time.Now().Add(30 * time.Second), Retained: true},
			current: {Principal: peer.Principal(), Deadline: time.Now().Add(time.Minute)},
		},
		RouteAuthorizations: map[localmesh.RouteOrigin]bool{origin: true, current: true},
	}
}

func TestRolePeerGate(t *testing.T) {
	self, peer := fixtureDevice(t, fixtureDeviceA), fixtureDevice(t, fixtureDeviceB)
	if !roleSnapshot(self, peer).HasLiteEndpoint(peer, TLSPort) {
		t.Fatal("valid Lite endpoint refused")
	}
	for name, change := range map[string]func(*localmesh.NodeSnapshot){
		"other device":          func(v *localmesh.NodeSnapshot) { v.Devices[0].Device = self.UUID() },
		"missing route":         func(v *localmesh.NodeSnapshot) { v.Routes = nil },
		"missing current proof": func(v *localmesh.NodeSnapshot) { delete(v.RouteProofs, *v.Devices[0].Route) },
		"missing proof":         func(v *localmesh.NodeSnapshot) { v.RouteProofs = nil },
		"different sequence":    func(v *localmesh.NodeSnapshot) { v.ForwardingRoutes[0].Seqno++ },
		"withdrawal":            func(v *localmesh.NodeSnapshot) { v.Devices[0].Withdraw = true },
		"unusable route":        func(v *localmesh.NodeSnapshot) { v.ForwardingRoutes[0].Metric = babel.Infinity },
		"stale proof": func(v *localmesh.NodeSnapshot) {
			for k, p := range v.RouteProofs {
				if !p.Retained {
					continue
				}
				p.Deadline = time.Now().Add(-time.Second)
				v.RouteProofs[k] = p
			}
		},
		"other platform": func(v *localmesh.NodeSnapshot) { v.Devices[0].Platform = localmesh.PlatformWendyOS },
		"other port":     func(v *localmesh.NodeSnapshot) { v.Devices[0].AppEndpoints[0].Port++ },
	} {
		v := roleSnapshot(self, peer)
		change(&v)
		if v.HasLiteEndpoint(peer, TLSPort) {
			t.Error(name)
		}
	}
}

type roleListener struct {
	net.Listener
	source net.Addr
}
type roleConn struct {
	net.Conn
	source net.Addr
}

func (c roleConn) RemoteAddr() net.Addr { return c.source }
func (l roleListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return roleConn{c, l.source}, nil
}

func TestRoleRPCAuthenticatedListener(t *testing.T) {
	a, b := fixtureCredentials(t)
	server, err := NewServer(b, allowPort(func(uint16) bool { t.Error("role request reached port authorizer"); return false }))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	server.SetRouteSnapshot(func() localmesh.NodeSnapshot { return roleSnapshot(b.Device, a.Device) })
	server.SetRoleRPC(func(ctx context.Context, peer meshid.Device, method uint16, c net.Conn) {
		if peer != a.Device || method != 1 {
			t.Error("incorrect authenticated request")
		}
		var n [2]byte
		if _, err := io.ReadFull(c, n[:]); err != nil || n != [2]byte{} {
			t.Error("wrong length", err)
		}
		c.Write([]byte{0, 2, 8, 1})
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- server.ServeTLS(ctx, roleListener{listener, &net.TCPAddr{IP: net.IP(a.Device.MeshAddress().AsSlice())}})
	}()
	d := net.Dialer{}
	address := netip.MustParseAddrPort(listener.Addr().String())
	conn, err := dialTLSChannel(ctx, a, b.Device, address, d.DialContext, func(secure *tls.Conn) error {
		_, err := secure.Write([]byte{'W', 'M', 'R', '1', 0, 1, 0, 0})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var got [4]byte
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadFull(conn, got[:]); err != nil || got != [4]byte{0, 2, 8, 1} {
		t.Fatalf("reply %x: %v", got, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRoleReplyRequiresCurrentEndpoint(t *testing.T) {
	// A length-prefixed reply can straddle a withdrawal. Even when all
	// payload bytes arrive in the final read, io.ReadFull must reject it.
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	self, peer := fixtureDevice(t, fixtureDeviceA), fixtureDevice(t, fixtureDeviceB)
	view := roleSnapshot(self, peer)
	conn := &roleReplyConn{Conn: a, ctx: ctx, valid: func() bool { return view.HasLiteEndpoint(peer, TLSPort) }}
	go func() { _, _ = b.Write([]byte{0, 2, 8, 1, 8, 1}) }()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	var buf [2]byte
	if _, err := io.ReadFull(conn, buf[:]); err != nil || buf != [2]byte{0, 2} {
		t.Fatal("valid header", err)
	}
	view.Devices[0].Withdraw = true
	if n, err := io.ReadFull(conn, buf[:]); n != 0 || err != ErrNoRoute {
		t.Fatalf("withdrawn endpoint: n=%d err=%v", n, err)
	}
	view.Devices[0].Withdraw = false
	cancel()
	if n, err := io.ReadFull(conn, buf[:]); n != 0 || err != context.Canceled {
		t.Fatalf("cancelled session: n=%d err=%v", n, err)
	}
}
