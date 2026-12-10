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
	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// Prime the LAN hints once at enrollment. Further browses are demand-driven and
// coalesced across all callers. Addresses are hints until the peer proves its identity.
type appLANDiscovery struct {
	mu        sync.Mutex
	rows      map[string]models.LANDevice
	refreshed time.Time
	request   chan struct{}
	changed   chan struct{} // non-nil while a browse is pending or in progress
}

const (
	lanHintFresh     = 5 * time.Second
	lanFirstHintWait = 250 * time.Millisecond
	// lanMissTTL is how long a peer that answered on none of its LAN addresses
	// goes straight to the routed mesh.
	lanMissTTL = 30 * time.Second
)

// A UDP attempt to a peer without a physical listener gets no error back and
// spends its whole budget, so the outcome is remembered per transport.
type lanMissKey struct {
	peer meshid.Device
	udp  bool
}

func (l *appLANRuntime) missed(key lanMissKey, now time.Time) bool {
	l.missMu.Lock()
	defer l.missMu.Unlock()
	until, ok := l.misses[key]
	if ok && !now.Before(until) {
		delete(l.misses, key)
		return false
	}
	return ok
}

// A zero deadline forgets the miss.
func (l *appLANRuntime) setMiss(key lanMissKey, until time.Time) {
	l.missMu.Lock()
	defer l.missMu.Unlock()
	if until.IsZero() {
		delete(l.misses, key)
		return
	}
	if l.misses == nil {
		l.misses = make(map[lanMissKey]time.Time)
	}
	l.misses[key] = until
}

func (d *appLANDiscovery) addresses(ctx context.Context, peer meshid.Device) []netip.AddrPort {
	d.mu.Lock()
	if time.Since(d.refreshed) > lanHintFresh && d.changed == nil {
		d.changed = make(chan struct{})
		d.request <- struct{}{}
	}
	// Keep the last completed snapshot until the new browse replaces it.
	// Every hint still needs an on-link route and an exact mTLS identity.
	// During startup there is no prior snapshot, so allow the initial browse
	// to deliver a late first sighting. Later misses briefly await a refresh.
	wait := ctx
	if !d.refreshed.IsZero() {
		var cancel context.CancelFunc
		wait, cancel = context.WithTimeout(ctx, lanFirstHintWait)
		defer cancel()
	}
	for {
		addrs := lanAddresses(d.rows, peer)
		changed := d.changed
		d.mu.Unlock()
		if len(addrs) > 0 || changed == nil {
			return addrs
		}
		select {
		case <-changed:
		case <-wait.Done():
			return nil
		}
		d.mu.Lock()
	}
}

func (d *appLANDiscovery) run(ctx context.Context) {
	for ctx.Err() == nil {
		scan, stop := context.WithTimeout(ctx, 2*time.Second)
		d.collect(discovery.StreamLAN(scan, discovery.StreamOptions{}))
		stop()
		select {
		case <-ctx.Done():
			return
		case <-d.request:
		}
	}
}

func (d *appLANDiscovery) collect(events <-chan discovery.LANEvent) {
	next := make(map[string]models.LANDevice)
	for e := range events {
		key := discoverycache.Key(e.Device.ID, e.Device.DisplayName)
		d.mu.Lock()
		if e.Supersedes != "" {
			delete(next, e.Supersedes)
			delete(d.rows, e.Supersedes)
		}
		switch e.Kind {
		case discovery.LANFound, discovery.LANUpdated:
			next[key] = e.Device
			d.rows[key] = e.Device
		case discovery.LANRetracted, discovery.LANOffline:
			delete(next, key)
			delete(d.rows, key)
		}
		if d.changed != nil {
			close(d.changed)
			d.changed = make(chan struct{})
		}
		d.mu.Unlock()
	}
	d.mu.Lock()
	d.rows = next
	d.refreshed = time.Now()
	if d.changed != nil {
		close(d.changed)
		d.changed = nil
	}
	d.mu.Unlock()
}

func lanAddresses(rows map[string]models.LANDevice, peer meshid.Device) []netip.AddrPort {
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
	lan := &appLANRuntime{client: client}
	lan.discovery.rows = make(map[string]models.LANDevice)
	lan.discovery.request = make(chan struct{}, 1)
	lan.discovery.changed = make(chan struct{})
	stopped := make(chan struct{})
	go func() { defer close(stopped); lan.discovery.run(ctx) }()
	a.lan.Store(lan)
	defer func() {
		a.lan.CompareAndSwap(lan, nil)
		client.Close()
		<-stopped
	}()
	enabled := func() bool {
		_, err := os.Stat(filepath.Join(configDir, meshDisabledFile))
		return errors.Is(err, os.ErrNotExist)
	}
	meshsession.ServePhysicalLAN(ctx, credentials, ingress, messages, enabled, a.mesh.logger)
}

func dialLANApplication[T any](ctx context.Context, a *MeshAppDialer, peer meshid.Device, port uint16, udp bool, open func(context.Context, *meshsession.Client, netip.AddrPort) (T, error)) (T, error) {
	var zero T
	lan := a.lan.Load()
	identity := a.mesh.identity()
	if lan == nil || !identity.device.IsValid() || peer.Tenant() != identity.device.Tenant() {
		return zero, meshsession.ErrNoRoute
	}
	started := a.mesh.now()
	miss := lanMissKey{peer, udp}
	if lan.missed(miss, started) {
		return zero, meshsession.ErrNoRoute
	}
	tried := false
	addresses := lan.discovery.addresses(ctx, peer)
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
		tried = true
		attempt, cancel := context.WithTimeout(setup, lanBudget)
		result, err := open(attempt, lan.client, netip.AddrPortFrom(addr.Addr(), servicePort))
		cancel()
		elapsed := float64(a.mesh.now().Sub(started).Milliseconds())
		if err == nil {
			lan.setMiss(miss, time.Time{})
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
	if tried {
		lan.setMiss(miss, a.mesh.now().Add(lanMissTTL))
	}
	a.mesh.metrics.RecordDial(peer, "lan-direct", "no_route", float64(a.mesh.now().Sub(started).Milliseconds()))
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
