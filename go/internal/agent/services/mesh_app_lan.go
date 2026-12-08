package services

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/mesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
	"github.com/wendylabsinc/wendy/go/internal/agent/mtls"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshappstream"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

// One short browse supplies hints for all local devices. Never learn a
// friendly-name binding from this cache. TLS verifies the requested principal.
type appLANDiscovery struct {
	mu      sync.Mutex
	rows    []models.LANDevice
	expires time.Time
	refresh singleflight.Group
}

func (d *appLANDiscovery) addresses(ctx context.Context, peer meshid.Device) []netip.AddrPort {
	d.mu.Lock()
	rows, expires := d.rows, d.expires
	d.mu.Unlock()
	if time.Now().After(expires) {
		ch := d.refresh.DoChan("browse", func() (any, error) {
			rows, err := discovery.CollectLANUntilTimeout(context.Background(), discovery.StreamOptions{}, 2*time.Second)
			if err == nil {
				d.mu.Lock()
				d.rows, d.expires = rows, time.Now().Add(5*time.Second)
				d.mu.Unlock()
			}
			return rows, err
		})
		select {
		case <-ctx.Done():
			return nil
		case result := <-ch:
			if result.Err != nil {
				return nil
			}
			rows = result.Val.([]models.LANDevice)
		}
	}
	var result []netip.AddrPort
	for _, row := range rows {
		if !row.IsMTLS || row.WendyLite || row.PrincipalURI != peer.Principal() || row.Port <= 0 || row.Port > 65535 {
			continue
		}
		for _, host := range append([]string{row.IPAddress}, row.Addresses...) {
			addr, err := netip.ParseAddr(host)
			if err != nil || addr.IsLoopback() || addr.IsUnspecified() || addr.IsMulticast() || meshid.MeshPrefix.Contains(addr) {
				continue
			}
			address := netip.AddrPortFrom(addr.Unmap(), uint16(row.Port))
			if !slices.Contains(result, address) {
				result = append(result, address)
			}
		}
	}
	return result
}

// dialLANApplication opens a device-pinned gRPC transport only to an on-link
// address. A successful open owns cc. A failure before admission can try
// another address, while a refusal from the verified app endpoint is final.
func dialLANApplication[T any](ctx context.Context, a *MeshAppDialer, peer meshid.Device, port uint16, udp bool, open func(context.Context, *grpc.ClientConn, meshIdentity) (T, error)) (T, error) {
	var zero T
	identity := a.mesh.identity()
	if !identity.device.IsValid() || peer.Tenant() != identity.device.Tenant() {
		return zero, meshsession.ErrNoRoute
	}
	addresses := a.lan.addresses(ctx, peer)
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if len(addresses) == 0 {
		return zero, meshsession.ErrNoRoute
	}
	config, err := mtls.NewClientTLSConfigExpectingDevice(identity.certPEM, identity.chainPEM, identity.keyPEM, a.mesh.logger, peer)
	if err != nil {
		return zero, err
	}
	// Bound total setup even when discovery returned many stale addresses.
	setup, stop := context.WithTimeout(ctx, 3*lanBudget)
	defer stop()
	started := a.mesh.now()
	for _, addr := range addresses {
		// The native management endpoint has its own authenticated routing
		// contract. Never treat its advertised port as a published app port.
		if !udp && port == addr.Port() {
			continue
		}
		if setup.Err() != nil {
			break
		}
		attempt, cancel := context.WithTimeout(setup, lanBudget)
		dial := func(ctx context.Context, _ string) (net.Conn, error) {
			conn, err := a.connectLAN(ctx, addr)
			if err != nil {
				return nil, err
			}
			// Enrollment replacement also retires any pending or established LAN RPC.
			return a.mesh.ownApplicationConnection(conn, nil, identity)
		}
		cc, err := grpc.NewClient(meshDialTarget, grpc.WithContextDialer(dial), grpc.WithTransportCredentials(credentials.NewTLS(config)))
		if err != nil {
			cancel()
			return zero, err
		}
		flow, err := open(attempt, cc, identity)
		timedOut := attempt.Err() != nil
		cancel()
		elapsed := float64(a.mesh.now().Sub(started).Milliseconds())
		if err == nil {
			a.mesh.metrics.RecordDial(peer, "lan-direct", "ok", elapsed)
			return flow, nil
		}
		_ = cc.Close()
		code := status.Code(err)
		if code == codes.Unavailable || code == codes.Unimplemented || (timedOut && (code == codes.Canceled || code == codes.DeadlineExceeded)) {
			continue
		}
		// Receivers predating open_udp reject the unknown first frame before
		// opening a socket. New peers report port denials as PermissionDenied.
		if udp && code == codes.InvalidArgument && status.Convert(err).Message() == "first MeshDial message must be open" {
			continue
		}
		a.mesh.metrics.RecordDial(peer, "lan-direct", "error", elapsed)
		return zero, err
	}
	if ctx.Err() != nil {
		return zero, ctx.Err()
	}
	return zero, meshsession.ErrNoRoute
}

func (a *MeshAppDialer) dialTCPOnLAN(ctx context.Context, peer meshid.Device, port uint16) (net.Conn, error) {
	return dialLANApplication(ctx, a, peer, port, false, func(attempt context.Context, cc *grpc.ClientConn, identity meshIdentity) (net.Conn, error) {
		stream, err := meshappstream.Dial(attempt, cc, port)
		if err != nil {
			return nil, err
		}
		return a.mesh.ownApplicationConnection(stream, cc.Close, identity)
	})
}

func (a *MeshAppDialer) DialUDPOnLAN(ctx context.Context, peer meshid.Device, port uint16, opts meshsession.UDPOptions) (mesh.UDPFlow, error) {
	return dialLANApplication(ctx, a, peer, port, true, func(attempt context.Context, cc *grpc.ClientConn, _ meshIdentity) (mesh.UDPFlow, error) {
		return openLANDatagrams(attempt, cc, port, opts)
	})
}
