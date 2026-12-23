//go:build linux

package meshsharing

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/wendylabsinc/wendy/go/internal/agent/hostnetwork"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/asyncdiag"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"go.uber.org/zap"
)

type grantedTunnel struct {
	peer         meshid.Device
	lease        tunnelLease
	tunnel       *internetTunnel
	acceptRules  []internetRule
	rules        []internetRule
	routingRules []netlink.Rule
	revoked      chan struct{}
	revokeOnce   sync.Once
}

func (g *grantedTunnel) isRevoked() bool {
	select {
	case <-g.revoked:
		return true
	default:
		return false
	}
}

type borrowedTunnel struct {
	grantedTunnel
	control     net.Conn
	done        chan struct{}
	stop        chan struct{}
	stopOnce    sync.Once
	started     time.Time
	controlLive atomic.Bool
}

// borrowedControlConn records locally observed control failure immediately, even
// while the heartbeat worker is waiting to acquire the policy lock for cleanup.
// Its expiry comes from the authenticated certificate paths in negotiateGatewayLease.
type borrowedControlConn struct {
	*expiryConn
	closed atomic.Bool
}

func (c *borrowedControlConn) Close() error {
	c.closed.Store(true)
	return c.expiryConn.Close()
}
func (c *borrowedControlConn) Read(b []byte) (int, error) {
	n, err := c.expiryConn.Read(b)
	if err != nil {
		c.closed.Store(true)
	}
	return n, err
}
func (c *borrowedControlConn) Write(b []byte) (int, error) {
	n, err := c.expiryConn.Write(b)
	if err != nil {
		c.closed.Store(true)
	}
	return n, err
}

// linuxTunnelPolicy owns the separate Internet overlay. Babel sees only the
// outer device ULA endpoints. All leases and Internet routes terminate here.
type linuxTunnelPolicy struct {
	mu                sync.Mutex
	credentials       *localmesh.Credentials
	server            io.Closer
	resolver          *localmesh.HostPolicy
	base              []internetRule
	shareRules        []internetRule
	forwarding6       bool
	pool              leasePool
	grants            map[uint16]*grantedTunnel
	borrowed          *borrowedTunnel
	dialer            leaseDialer
	sharing, upstream string
	uplinkPrefixes6   []string
	donorRouting      donorRouting
	dns               *exec.Cmd
	dnsDone           chan error
	closed            bool
	probeIPv6         func(context.Context, string, string) bool
	borrowers         sync.WaitGroup
	logger            atomic.Pointer[zap.Logger]
}

func (p *linuxTunnelPolicy) SetLogger(logger *zap.Logger) { p.logger.Store(logger) }

func (p *linuxTunnelPolicy) reportControlEnd(event controlEnd) {
	logger := p.logger.Load()
	if logger == nil {
		return
	}
	fields := []zap.Field{
		zap.String("role", event.role), zap.String("phase", event.phase), zap.String("reason", event.reason),
		zap.String("peer_principal", event.peer.Principal()), zap.Uint16("slot", event.lease.Slot),
		zap.Time("ended_at", event.endedAt), zap.Duration("elapsed", event.elapsed),
		zap.Error(event.err), zap.NamedError("cleanup_error", event.cleanupErr)}
	if !event.expires.IsZero() {
		fields = append(fields, zap.Time("credential_expires_at", event.expires))
	}
	if event.role == "gateway" {
		fields = append(fields, zap.Uint64("heartbeats", event.heartbeats))
	}
	asyncdiag.Log(logger, zap.InfoLevel, "Wendy Net gateway control ended", fields...)
}

// Caller holds p.mu, so old and desired sharing inputs describe one decision.
func (p *linuxTunnelPolicy) reportSharingChange(reason, iface, upstream string, ipv6, routesChanged bool, err error) {
	if logger := p.logger.Load(); logger != nil {
		previousIPv6 := len(p.uplinkPrefixes6) > 0
		fields := []zap.Field{zap.String("reason", reason),
			zap.String("interface", iface), zap.String("previous_interface", p.sharing),
			zap.Bool("interface_changed", iface != p.sharing), zap.Bool("resolver_changed", upstream != p.upstream),
			zap.Bool("ipv6", ipv6), zap.Bool("previous_ipv6", previousIPv6), zap.Bool("ipv6_changed", ipv6 != previousIPv6),
			zap.Int("granted_leases", len(p.grants)), zap.Error(err)}
		if reason == "reconfigure" || reason == "sharing-disabled" {
			fields = append(fields, zap.Bool("routes_changed", routesChanged))
		}
		asyncdiag.Log(logger, zap.InfoLevel, "Wendy Net gateway sharing changed", fields...)
	}
}

func newLinuxTunnelPolicy(ctx context.Context, credentials *localmesh.Credentials) (p *linuxTunnelPolicy, err error) {
	if credentials == nil || !credentials.Device.IsValid() {
		return nil, errors.New("Wendy Net Internet sharing requires credentials")
	}
	p = &linuxTunnelPolicy{credentials: credentials, grants: map[uint16]*grantedTunnel{}, resolver: &localmesh.HostPolicy{}, probeIPv6: probeUplinkIPv6}
	p.dialer.dial = func(ctx context.Context, gateway meshid.Device) (net.Conn, tunnelLease, error) {
		return dialGatewayLease(ctx, credentials, gateway)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, p.Close())
		}
	}()
	// Delete stale links first, removing old default and return routes before
	// reclaiming firewall entries or making any address available again.
	if err = reclaimInternetTunnels(); err != nil {
		return p, err
	}
	if err = reclaimDonorRouting(); err != nil {
		return p, err
	}
	// A crashed old-kernel gateway may still have global IPv6 forwarding
	// enabled. Restore that baseline before removing its firewall fallback.
	if err = hostnetwork.ReconcileIPv6Forwarding(); err != nil {
		return p, err
	}
	if err = checkLeasePoolsAvailable(); err != nil {
		return p, err
	}
	if err = reclaimInternetRules(ctx); err != nil {
		return p, err
	}
	for _, pool := range []string{leaseIPv4Pool, leaseIPv6Pool} {
		if err = flushTunnelConntrack(netip.MustParsePrefix(pool)); err != nil {
			return p, err
		}
	}
	if err = hostnetwork.AcquireForwarding("mesh-internet"); err != nil {
		return p, err
	}
	if err = hostnetwork.InitBridgeInternetChain(); err != nil {
		return p, err
	}
	for _, family := range []string{"iptables", "ip6tables"} {
		for _, direction := range []string{"-i", "-o"} {
			if err = addInternetRule(ctx, &p.base, family, "filter", "FORWARD", direction, tunnelPrefix+"+", "-j", "DROP"); err != nil {
				return p, err
			}
		}
		// Inner packets cannot reach this host's local services. DNS and lease
		// control use the authenticated outer mesh ULA path instead.
		if err = addInternetRule(ctx, &p.base, family, "filter", "INPUT", "-i", tunnelPrefix+"+", "-j", "DROP"); err != nil {
			return p, err
		}
	}
	p.server, err = startLeaseServer(ctx, credentials, p)
	return p, err
}

func (p *linuxTunnelPolicy) SetDNS(ctx context.Context, iface, address string) error {
	return p.resolver.SetDNS(ctx, iface, address)
}

// A LAN host can have a global IPv6 address. Exclude the subnets assigned
// to the selected uplink, including addresses installed with noprefixroute.
func ipv6UplinkPrefixes(iface string) []string {
	link, err := netlink.LinkByName(iface)
	if err != nil {
		return nil
	}
	addresses, err := netlink.AddrList(link, netlink.FAMILY_V6)
	if err != nil {
		return nil
	}
	var prefixes []string
	for _, address := range addresses {
		ip, ok := netip.AddrFromSlice(address.IP)
		if !ok || !ip.IsGlobalUnicast() || ip.IsPrivate() {
			continue
		}
		bits, _ := address.Mask.Size()
		if bits > 0 {
			prefixes = append(prefixes, netip.PrefixFrom(ip, bits).Masked().String())
		}
	}
	if len(prefixes) == 0 {
		return nil
	}
	routes, err := netlink.RouteList(link, netlink.FAMILY_V6)
	if err != nil {
		return nil
	}
	for _, route := range routes {
		if route.Dst == nil || route.Dst.String() == "::/0" {
			// Ignore address ordering and multiple addresses in the same subnet.
			slices.Sort(prefixes)
			return slices.Compact(prefixes)
		}
	}
	return nil
}

func (p *linuxTunnelPolicy) SetSharing(ctx context.Context, iface, upstream string) (err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errors.New("Wendy Net Internet policy closed")
	}
	if iface != "" && (!validPhysicalName(iface) || net.ParseIP(upstream) == nil) {
		return errors.New("invalid sharing uplink or DNS")
	}
	for _, grant := range p.grants {
		if grant.isRevoked() {
			// A prior cleanup may have hit an xtables lock or transient
			// netlink error. Retry while retaining the address reservation.
			if err := p.revokeLocked(ctx, grant); err != nil {
				return err
			}
		}
	}
	var prefixes6 []string
	if iface != "" {
		prefixes6 = ipv6UplinkPrefixes(iface)
		if len(prefixes6) > 0 && !p.probeIPv6(ctx, iface, upstream) {
			prefixes6 = nil
		}
	}
	share6 := len(prefixes6) > 0
	var routes []netlink.Route
	if iface != "" {
		routes, err = selectedDonorRoutes(iface, share6)
		if err != nil {
			p.reportSharingChange("native-route-read-failed", iface, upstream, share6, false, err)
			return errors.Join(err, p.stopSharingLocked(ctx))
		}
	}
	if p.dnsDone != nil {
		select {
		case exit := <-p.dnsDone:
			p.dnsDone <- exit
			p.reportSharingChange("resolver-exited", iface, upstream, share6, false, exit)
			return errors.Join(fmt.Errorf("Wendy Net DNS proxy stopped: %v", exit), p.stopSharingLocked(ctx))
		default:
		}
	}
	routesChanged := !sameDonorRoutes(routes, p.donorRouting.routes) || !slices.Equal(prefixes6, p.uplinkPrefixes6)
	if iface == p.sharing && upstream == p.upstream && !routesChanged && (iface != "" || (len(p.grants) == 0 && len(p.shareRules) == 0 && !p.forwarding6)) {
		return nil
	}
	reason := "reconfigure"
	if iface == "" {
		reason = "sharing-disabled"
	}
	p.reportSharingChange(reason, iface, upstream, share6, routesChanged, nil)
	if err = p.stopSharingLocked(ctx); err != nil {
		return err
	}
	if iface == "" {
		return nil
	}
	if p.borrowed != nil {
		return errors.New("cannot share a borrowed Internet route")
	}
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			err = errors.Join(err, p.stopSharingLocked(cleanup))
		}
	}()
	if err = p.donorRouting.install(routes); err != nil {
		return err
	}
	if share6 {
		if err = hostnetwork.AcquireIPv6Forwarding("mesh-internet"); err != nil {
			return errors.Join(err, hostnetwork.ReconcileIPv6Forwarding())
		}
		p.forwarding6 = true
	}
	listen := p.credentials.Device.MeshAddress().String()
	if err = addInternetRule(ctx, &p.shareRules, "ip6tables", "filter", "INPUT", "-i", "wlmp+", "-d", listen, "-p", "tcp", "--dport", fmt.Sprint(leaseControlPort), "-j", "ACCEPT"); err != nil {
		return err
	}
	for _, proto := range []string{"udp", "tcp"} {
		if err = addInternetRule(ctx, &p.shareRules, "ip6tables", "filter", "INPUT", "!", "-i", "wlmp+", "-d", listen, "-p", proto, "--dport", "53", "-j", "DROP"); err != nil {
			return err
		}
	}
	args := []string{
		"--conf-file=/dev/null", "--keep-in-foreground", "--no-resolv", "--no-hosts",
		"--bogus-priv", "--stop-dns-rebind", "--bind-interfaces", "--listen-address=" + listen,
		"--server=" + upstream + "@" + iface, "--cache-size=150", "--pid-file=",
	}
	if _, err = command(ctx, "dnsmasq", append(args, "--test")...); err != nil {
		return err
	}
	p.dns = exec.Command("dnsmasq", args...)
	if err = p.dns.Start(); err != nil {
		p.dns = nil
		return err
	}
	p.dnsDone = make(chan error, 1)
	cmd, done := p.dns, p.dnsDone
	go func() { done <- cmd.Wait() }()
	select {
	case exit := <-done:
		done <- exit
		return fmt.Errorf("Wendy Net DNS proxy failed to start: %v", exit)
	case <-time.After(150 * time.Millisecond):
	}
	p.sharing, p.upstream, p.uplinkPrefixes6 = iface, upstream, prefixes6
	return nil
}

func (p *linuxTunnelPolicy) stopSharingLocked(ctx context.Context) error {
	// Refuse new grants before tearing down any old grants.
	p.sharing, p.upstream, p.uplinkPrefixes6 = "", "", nil
	var errs []error
	for _, grant := range p.grants {
		errs = append(errs, p.revokeLocked(ctx, grant))
	}
	if len(p.grants) == 0 {
		errs = append(errs, p.donorRouting.close())
	}
	if p.dns != nil {
		_ = p.dns.Process.Kill()
		<-p.dnsDone
		p.dns, p.dnsDone = nil, nil
	}
	if p.forwarding6 && len(p.grants) == 0 {
		if err := hostnetwork.ReleaseIPv6Forwarding("mesh-internet"); err != nil {
			return errors.Join(errors.Join(errs...), err)
		}
		p.forwarding6 = false
	}
	errs = append(errs, removeInternetRules(ctx, &p.shareRules))
	return errors.Join(errs...)
}

func (p *linuxTunnelPolicy) Grant(ctx context.Context, peer meshid.Device) (lease tunnelLease, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return lease, err
	}
	if p.closed || p.sharing == "" {
		return lease, errors.New("gateway is not sharing an uplink")
	}
	if len(p.grants) >= maxLeaseConnections {
		return lease, errors.New("gateway lease capacity reached")
	}
	if !peer.IsValid() || peer == p.credentials.Device || peer.Tenant() != p.credentials.Device.Tenant() {
		return lease, errors.New("invalid gateway borrower")
	}
	lease, err = p.pool.allocate(peer)
	if err != nil {
		return lease, err
	}
	lease.IPv6 = len(p.uplinkPrefixes6) > 0
	grant := &grantedTunnel{peer: peer, lease: lease, revoked: make(chan struct{})}
	p.grants[lease.Slot] = grant
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err = errors.Join(err, p.revokeLocked(cleanup, grant))
		}
	}()
	grant.tunnel, err = createInternetTunnelDown(fmt.Sprintf("%s%x", tunnelPrefix, lease.Slot), p.credentials.Device, peer)
	if err != nil {
		return lease, err
	}
	// Rules are inserted at the head of FORWARD, so the broad ACCEPT
	// exists briefly before its REJECTs. Keep the tunnel down until both
	// the firewall and source-specific routing are in place.
	if err = grantTunnelEgress(ctx, grant, p.sharing, p.uplinkPrefixes6); err != nil {
		return lease, err
	}
	if err = addDonorLeaseRules(grant.tunnel.link.Name, lease, &grant.routingRules); err != nil {
		return lease, err
	}
	if err = allowLeaseIngress(ctx, &grant.rules, p.credentials.Device, peer, lease, true); err != nil {
		return lease, err
	}
	if err = netlink.LinkSetUp(grant.tunnel.link); err != nil {
		return lease, err
	}
	if err = grant.tunnel.route(lease.address4(), false); err != nil {
		return lease, err
	}
	if lease.IPv6 {
		if err = grant.tunnel.route(lease.address6(), false); err != nil {
			return lease, err
		}
	}
	return lease, nil
}

func (p *linuxTunnelPolicy) revokeLocked(ctx context.Context, grant *grantedTunnel) error {
	grant.revokeOnce.Do(func() { close(grant.revoked) })
	// Delete the tunnel first, so new packets cannot race conntrack flushing.
	var closeErr error
	if grant.tunnel != nil {
		closeErr = grant.tunnel.close()
		if closeErr == nil {
			grant.tunnel = nil
		}
	}
	// Even if the link is still live, withdraw both families' permissions.
	// Keep all destination guards and the slot until both steps succeed.
	if err := errors.Join(closeErr, removeInternetRules(ctx, &grant.acceptRules)); err != nil {
		return err
	}
	if err := removeDonorLeaseRules(&grant.routingRules); err != nil {
		return errors.Join(err, removeInternetRules(ctx, &grant.rules))
	}
	if err := removeInternetRules(ctx, &grant.rules); err != nil {
		return err
	}
	if err := flushLease(grant.lease); err != nil {
		return err
	}
	delete(p.grants, grant.lease.Slot)
	p.pool.release(grant.peer, grant.lease)
	return nil
}

func (p *linuxTunnelPolicy) Revoke(ctx context.Context, peer meshid.Device, lease tunnelLease) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	grant := p.grants[lease.Slot]
	if grant == nil || grant.peer != peer || grant.lease != lease {
		return nil
	}
	return p.revokeLocked(ctx, grant)
}

func (p *linuxTunnelPolicy) LeaseActive(peer meshid.Device, lease tunnelLease) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	grant := p.grants[lease.Slot]
	return !p.closed && p.sharing != "" && grant != nil && grant.peer == peer && grant.lease == lease &&
		grant.tunnel != nil && !grant.isRevoked()
}

func (p *linuxTunnelPolicy) LeaseDone(peer meshid.Device, lease tunnelLease) <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	grant := p.grants[lease.Slot]
	if grant != nil && grant.peer == peer && grant.lease == lease {
		return grant.revoked
	}
	done := make(chan struct{})
	close(done)
	return done
}

// ActiveGatewayLease is reachability evidence only for the currently installed,
// authenticated donor. Signed capability and routed identity checks remain the
// controller's responsibility; this never makes a new donor eligible.
func (p *linuxTunnelPolicy) ActiveGatewayLease(peer meshid.Device) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.activeGatewayLeaseLocked(peer)
}

func (p *linuxTunnelPolicy) activeGatewayLeaseLocked(peer meshid.Device) bool {
	b := p.borrowed
	if p.closed || !peer.IsValid() || b == nil || b.peer != peer || !b.lease.valid() ||
		b.tunnel == nil || b.tunnel.link == nil || b.stop == nil || b.done == nil || !b.controlLive.Load() {
		return false
	}
	control, ok := b.control.(*borrowedControlConn)
	if !ok || control.closed.Load() {
		return false
	}
	expiry := control.currentExpiry()
	if expiry.IsZero() || !time.Now().Before(expiry) {
		return false
	}
	select {
	case <-b.stop:
		return false
	default:
	}
	select {
	case <-b.done:
		return false
	default:
	}
	return true
}

func (p *linuxTunnelPolicy) SetGateway(ctx context.Context, peer meshid.Device) (err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errors.New("Wendy Net Internet policy closed")
	}
	if p.activeGatewayLeaseLocked(peer) {
		return nil
	}
	if !peer.IsValid() {
		// Withdrawal also abandons a negotiation that is still in flight.
		p.dialer.stop()
	}
	if err = p.stopBorrowingLocked(ctx); err != nil {
		return err
	}
	if !peer.IsValid() {
		return nil
	}
	if p.sharing != "" || len(p.grants) != 0 {
		return errors.New("cannot borrow Internet while sharing an uplink")
	}
	control, lease, err := p.dialer.await(ctx, peer)
	if err != nil {
		return err
	}
	// Only the authenticated, expiry-bounded production connection can support
	// active-lease reachability. Reject an unbounded connection before installation.
	bounded, ok := control.(*expiryConn)
	if !ok || bounded == nil || bounded.currentExpiry().IsZero() || !time.Now().Before(bounded.currentExpiry()) {
		_ = control.Close()
		return errors.New("gateway control has no valid credential expiry")
	}
	control = &borrowedControlConn{expiryConn: bounded}
	b := &borrowedTunnel{grantedTunnel: grantedTunnel{peer: peer, lease: lease}, control: control, done: make(chan struct{}), stop: make(chan struct{}), started: time.Now()}
	p.borrowed = b
	defer func() {
		if err != nil {
			close(b.done)
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err = errors.Join(err, p.stopBorrowingLocked(cleanup))
		}
	}()
	b.tunnel, err = newInternetTunnel(tunnelPrefix+"b", p.credentials.Device, peer)
	if err != nil {
		return err
	}
	if err = allowLeaseIngress(ctx, &b.rules, p.credentials.Device, peer, lease, false); err != nil {
		return err
	}
	for _, address := range []netip.Addr{lease.address4(), lease.address6()} {
		if address.Is6() && !lease.IPv6 {
			continue
		}
		if err = b.tunnel.assign(address); err != nil {
			return err
		}
		family := "iptables"
		if address.Is6() {
			family = "ip6tables"
		}
		if err = addInternetRule(ctx, &b.rules, family, "nat", "POSTROUTING", "-o", b.tunnel.link.Name, "-j", "MASQUERADE"); err != nil {
			return err
		}
		if err = addInternetRule(ctx, &b.rules, family, "filter", "INPUT", "-i", b.tunnel.link.Name, "-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "ACCEPT"); err != nil {
			return err
		}
		// Containers are IPv4-only. Their existing explicit CNI Internet
		// grants are the only forwarding grants on the borrower.
		if address.Is4() {
			for _, direction := range []string{"-i", "-o"} {
				if err = addInternetRule(ctx, &b.rules, family, "mangle", "FORWARD", direction, b.tunnel.link.Name, "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN", "-j", "TCPMSS", "--clamp-mss-to-pmtu"); err != nil {
					return err
				}
				if err = addInternetRule(ctx, &b.rules, family, "filter", "FORWARD", direction, b.tunnel.link.Name, "-j", hostnetwork.BridgeInternetChain); err != nil {
					return err
				}
			}
		}
		if err = b.tunnel.route(address, true); err != nil {
			return err
		}
	}
	b.controlLive.Store(true)
	p.borrowers.Add(1)
	go p.watchBorrowed(b)
	return nil
}

func (p *linuxTunnelPolicy) watchBorrowed(b *borrowedTunnel) {
	defer p.borrowers.Done()
	defer close(b.done)
	defer func() { b.stopOnce.Do(func() { close(b.stop) }); _ = b.control.Close() }()
	err := exchangeLeaseHeartbeats(b.control, b.stop, leaseHeartbeatInterval, leaseHeartbeatMinInterval, leaseHeartbeatTimeout)
	b.controlLive.Store(false)
	ended := controlEnd{role: "borrower", phase: "heartbeat-exchange", peer: b.peer, lease: b.lease, err: err, endedAt: time.Now()}
	var failure *heartbeatFailure
	if errors.As(err, &failure) {
		ended.phase = failure.phase
	}
	if !b.started.IsZero() {
		ended.elapsed = time.Since(b.started)
	}
	switch bounded := b.control.(type) {
	case *expiryConn:
		ended.expires = bounded.currentExpiry()
	case *borrowedControlConn:
		ended.expires = bounded.currentExpiry()
	}
	select {
	case <-b.stop:
		ended.reason = "local-stop"
	default:
		ended.reason = controlEndReason(nil, ended.expires, nil, err)
	}
	p.reportControlEnd(ended)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.borrowed == b {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = p.stopBorrowingLocked(ctx)
	}
}

func (p *linuxTunnelPolicy) stopBorrowingLocked(ctx context.Context) error {
	b := p.borrowed
	if b == nil {
		return nil
	}
	b.controlLive.Store(false)
	b.stopOnce.Do(func() { close(b.stop) })
	_ = b.control.Close()
	if b.tunnel != nil {
		if err := b.tunnel.close(); err != nil {
			return errors.Join(err, removeInternetRules(ctx, &b.rules))
		}
		b.tunnel = nil
	}
	if err := removeInternetRules(ctx, &b.rules); err != nil {
		return err
	}
	if err := flushLease(b.lease); err != nil {
		return err
	}
	p.borrowed = nil
	return nil
}

func (p *linuxTunnelPolicy) Close() error {
	p.mu.Lock()
	p.closed = true
	server := p.server
	p.server = nil
	p.mu.Unlock()
	var errs []error
	if server != nil {
		// The drained server can report a historical lease-cleanup failure.
		// Keep that error for this attempt; subsequent Close calls retry the
		// retained grants below instead of replaying the same stale error.
		errs = append(errs, server.Close())
	}
	p.mu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	p.dialer.stop()
	errs = append(errs, p.stopBorrowingLocked(ctx), p.stopSharingLocked(ctx), p.resolver.Close())
	if p.borrowed == nil && len(p.grants) == 0 && !p.forwarding6 {
		errs = append(errs, removeInternetRules(ctx, &p.base), hostnetwork.ReleaseForwarding("mesh-internet"))
	}
	p.mu.Unlock()
	p.borrowers.Wait()
	return errors.Join(errs...)
}

// Only a live lease opens encapsulation between its two mesh addresses.
// The gateway also answers DNS for that borrower while the grant is active.
func allowLeaseIngress(ctx context.Context, rules *[]internetRule, self, peer meshid.Device, lease tunnelLease, donor bool) error {
	allow := func(match ...string) error {
		args := append([]string{"-i", "wlmp+", "-s", peer.MeshAddress().String(), "-d", self.MeshAddress().String()}, match...)
		return addInternetRule(ctx, rules, "ip6tables", "filter", "INPUT", append(args, "-j", "ACCEPT")...)
	}
	if err := allow("-p", "4"); err != nil {
		return err
	}
	if lease.IPv6 {
		if err := allow("-p", "41"); err != nil {
			return err
		}
	}
	if donor {
		for _, proto := range []string{"udp", "tcp"} {
			if err := allow("-p", proto, "--dport", "53"); err != nil {
				return err
			}
		}
	}
	return nil
}
