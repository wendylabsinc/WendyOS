package services

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/mesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
	"github.com/wendylabsinc/wendy/go/internal/agent/udpmessage"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"golang.org/x/sync/singleflight"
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

// The LAN pool follows enrollment, independently of overlay participation and route pruning.
func (a *MeshAppDialer) RunPhysicalLAN(ctx context.Context, credentials *localmesh.Credentials, ingress meshsession.Authorizer, messages *udpmessage.Manager, configDir string) {
	client, err := meshsession.NewPhysicalLANClient(credentials, messages)
	if err != nil {
		return
	}
	a.lanClient.Store(client)
	defer func() {
		a.lanClient.CompareAndSwap(client, nil)
		client.Close()
	}()
	enabled := func() bool {
		_, err := os.Stat(filepath.Join(configDir, meshDisabledFile))
		return errors.Is(err, os.ErrNotExist)
	}
	meshsession.ServePhysicalLAN(ctx, credentials, ingress, messages, enabled, a.mesh.logger)
}

func dialLANApplication[T any](ctx context.Context, a *MeshAppDialer, peer meshid.Device, port uint16, udp bool, open func(context.Context, *meshsession.Client, netip.AddrPort) (T, error)) (T, error) {
	var zero T
	client := a.lanClient.Load()
	identity := a.mesh.identity()
	if client == nil || !identity.device.IsValid() || peer.Tenant() != identity.device.Tenant() {
		return zero, meshsession.ErrNoRoute
	}
	addresses := a.lan.addresses(ctx, peer)
	started := a.mesh.now()
	setup, stop := context.WithTimeout(ctx, 3*lanBudget)
	defer stop()
	for _, addr := range addresses {
		if setup.Err() != nil {
			break
		}
		servicePort := uint16(meshsession.TLSPort)
		if udp {
			servicePort = meshsession.Port
		} else if port == addr.Port() {
			// The native agent has its own authenticated management path.
			continue
		}
		attempt, cancel := context.WithTimeout(setup, lanBudget)
		result, err := open(attempt, client, netip.AddrPortFrom(addr.Addr(), servicePort))
		cancel()
		elapsed := float64(a.mesh.now().Sub(started).Milliseconds())
		if err == nil {
			a.mesh.metrics.RecordDial(peer, "lan-direct", "ok", elapsed)
			return result, nil
		}
		if errors.Is(err, meshsession.ErrDenied) || errors.Is(err, udpmessage.ErrCapacity) || errors.Is(err, udpmessage.ErrClosed) || errors.Is(err, udpmessage.ErrMalformed) {
			a.mesh.metrics.RecordDial(peer, "lan-direct", "error", elapsed)
			return zero, err
		}
	}
	if ctx.Err() != nil {
		return zero, ctx.Err()
	}
	return zero, meshsession.ErrNoRoute
}

func (a *MeshAppDialer) dialTCPOnLAN(ctx context.Context, peer meshid.Device, port uint16) (net.Conn, error) {
	return dialLANApplication(ctx, a, peer, port, false, func(attempt context.Context, c *meshsession.Client, addr netip.AddrPort) (net.Conn, error) {
		return c.DialTLS(attempt, peer, addr, port)
	})
}

func (a *MeshAppDialer) DialUDPOnLAN(ctx context.Context, peer meshid.Device, port uint16, opts meshsession.UDPOptions) (mesh.UDPFlow, error) {
	return dialLANApplication(ctx, a, peer, port, true, func(attempt context.Context, c *meshsession.Client, addr netip.AddrPort) (mesh.UDPFlow, error) {
		return c.DialUDP(attempt, peer, addr, port, opts)
	})
}
