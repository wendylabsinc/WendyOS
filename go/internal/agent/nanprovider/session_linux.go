//go:build linux

package nanprovider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	quic "github.com/quic-go/quic-go"
	"github.com/vishvananda/netlink"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/nancontrol"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

// LinkNode is the common Babel node shared with configured TCP and other
// carriers. AttachWithCost verifies the wendy net hello after QUIC mutual TLS.
type LinkNode interface {
	AttachWithCost(context.Context, meshid.Device, *quic.Conn, uint16) error
}

var _ LinkNode = (*localmesh.Node)(nil)

// NAN costs twice a configured TCP link. BLE will use a substantially larger
// metric so a healthy NAN path remains preferred.
const NANLinkCost uint16 = 512

// Provider owns one Wi-Fi Aware session and its NDI. The caller owns and runs
// the shared localmesh Node. Recreate this provider when enrolled identity or
// trust material changes. Run bounds recovery within each outage; a minute
// with an authenticated neighbor rearms its private-interface retry. Radio-wide
// management recovery is limited to one attempt per supplicant session.
// It drains owned NDPs before removing the NDI.
type Provider struct {
	Limits       localmesh.CarrierLimits
	neighbors    *nanNeighborRefs
	Credentials  *localmesh.Credentials
	Node         LinkNode
	Selection    *localmesh.PeerSelection
	Logger       *zap.Logger
	DataSchedule *localmesh.NANSchedule
	// Status receives local setup readiness/failure, not peer reachability.
	// The optional callback must return promptly.
	Status func(localmesh.CarrierStatus)
}

var errUpgradeNAN = errors.New("update WendyOS to use Wi-Fi Aware mesh networking: the installed NAN helper lacks mesh firewall support")

func (p Provider) Run(parent context.Context) error {
	err := p.run(parent)
	if !errors.Is(err, errUpgradeNAN) {
		return err
	}
	// An OS update restarts the agent. Release all reservations before
	// parking this carrier so app-owned sessions remain available.
	if p.Status != nil {
		p.Status(localmesh.CarrierStatus{Err: err})
	}
	<-parent.Done()
	return parent.Err()
}

func (p Provider) run(parent context.Context) error {
	if p.Credentials == nil || p.Node == nil {
		return errors.New("NAN provider needs credentials and a wendy net node")
	}
	if p.Selection == nil {
		if node, ok := p.Node.(interface{ Snapshot() localmesh.NodeSnapshot }); ok {
			p.Selection = localmesh.NewPeerSelection(node.Snapshot)
		}
	}
	id := p.Credentials.Device
	logger := p.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	schedule := nanSchedule{
		settings: p.DataSchedule.Effective(),
		recoverHighBand: func(ctx context.Context, frequency uint32) {
			scanForNANRegulatoryDomain(ctx, frequency, logger)
		},
	}
	if !schedule.settings.LowBand.Enabled && !schedule.settings.HighBand.Enabled {
		if p.Status != nil {
			p.Status(localmesh.CarrierStatus{Waiting: true, Detail: "both Wi-Fi Aware data bands are disabled"})
		}
		<-parent.Done()
		return parent.Err()
	}
	if report := p.Status; report != nil {
		p.Status = func(status localmesh.CarrierStatus) {
			if status.Ready {
				status.Detail = schedule.detail
			}
			report(status)
		}
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	release, err := reserveNDI(ctx)
	if err != nil {
		return err
	}
	defer release()
	_, err = reclaimOwnedNDI(ctx, id)
	if err != nil {
		return err
	}
	ownsSession, err := prepareSharedSession(ctx, id, &schedule)
	if ownsSession {
		defer releaseSharedSession(id, logger)
	}
	if err != nil {
		return err
	}
	// A false-connected NDP first gets an NDI-only reset. If a second epoch
	// still has no RX, an agent-owned nan0 gets one stop/start. The helper's
	// stop preserves the supplicant and station Wi-Fi; P2P restoration is an
	// explicit, separate operation. External nan0 is never restarted here.
	// Pin the global socket across NDI and nan0 resets. Only replacement of
	// the supplicant itself should give a parked provider a new recovery budget.
	const globalControl = "/run/wpa_supplicant/global"
	supplicant := pinControlSocket(globalControl)
	if supplicant != nil {
		defer supplicant.Close()
	}
	recovery := nanRecovery{ownsSession: ownsSession}
	for {
		err := p.runNDIEpoch(ctx, id, logger, &recovery)
		if err != nil && ctx.Err() == nil && p.Status != nil {
			p.Status(localmesh.CarrierStatus{Err: err})
		}
		if errors.Is(err, errSoftNANRecovery) {
			switch recovery.next(errors.Is(err, errNoRXNANRecovery)) {
			case resetNDI:
				logger.Warn("NAN data path unavailable; recreating only agent-owned NDI and service handles")
				continue
			case resetOwnedSession:
				logger.Warn("NAN data path unavailable after NDI reset; restarting agent-owned NAN interface")
				if err = restartOwnedNAN(ctx, id, &schedule); err == nil {
					continue
				}
				logger.Warn("NAN interface recovery failed", zap.Error(err))
			}
		}
		if recovery.attempted() && err != nil && ctx.Err() == nil {
			logger.Error("NAN recovery exhausted; waiting for supplicant replacement or carrier reconfiguration", zap.Error(err))
			if err := waitForSupplicantReplacement(ctx, supplicant, globalControl, 2*time.Second); err != nil {
				return err
			}
			return fmt.Errorf("supplicant replaced after NAN recovery: %w", err)
		}
		return err
	}
}

// An O_PATH descriptor keeps the old inode from being reused after unlink.
// It neither connects to the daemon nor changes its control socket permissions.
func pinControlSocket(path string) *os.File {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil
	}
	f := os.NewFile(uintptr(fd), path)
	if st, err := f.Stat(); err != nil || st.Mode()&os.ModeSocket == 0 {
		f.Close()
		return nil
	}
	return f
}

func waitForSupplicantReplacement(ctx context.Context, original *os.File, path string, interval time.Duration) error {
	if original == nil {
		<-ctx.Done()
		return ctx.Err()
	}
	previous, err := original.Stat()
	if err != nil {
		<-ctx.Done()
		return ctx.Err()
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		current, err := os.Lstat(path)
		if err == nil && current.Mode()&os.ModeSocket != 0 && !os.SameFile(previous, current) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Both helper generations print the command list and exit 2 on an
// unknown command. Only a recognized legacy usage response is permanent.
func checkMeshHelper(output string, err error) error {
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 2 || !strings.HasPrefix(output, "Usage: wendyos-nan ") {
		if err == nil {
			return errors.New("unexpected NAN helper usage response")
		}
		return err
	}
	legacy := false
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "mesh-ndi-create":
			return nil
		case "ndi-create":
			legacy = true
		}
	}
	if legacy {
		return errUpgradeNAN
	}
	return err
}

func prepareSharedSession(ctx context.Context, id meshid.Device, schedule *nanSchedule) (own bool, err error) {
	unlock, err := nancontrol.Lock(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	status, err := helperOutput(ctx, "status")
	if err != nil && !absentNANStatus(status, err) {
		// Generic Linux hosts can lack both the WendyOS helper and any Wi-Fi
		// PHY. Missing tooling with a PHY present remains a setup fault.
		phys, scanErr := os.ReadDir("/sys/class/ieee80211")
		if errors.Is(scanErr, os.ErrNotExist) || (scanErr == nil && len(phys) == 0) {
			return own, fmt.Errorf("%w: no Wi-Fi PHY", localmesh.ErrNoCarrierHardware)
		}
		return own, err
	}
	// A stopped nan0 still belongs to its existing creator. Recovering our
	// private NDI also does not establish ownership of that shared interface.
	present := err == nil
	if err := checkMeshHelper(helperOutput(ctx, "help")); err != nil {
		return false, err
	}
	var currentSocket socketIdentity
	if present {
		currentSocket, err = nanControlSocketIdentity()
		if err != nil {
			return own, fmt.Errorf("existing NAN control socket missing: %w", err)
		}
	}
	marked, err := sessionOwnerMatches(id, currentSocket)
	if err != nil {
		return own, err
	}
	plan := planSession(present, marked)
	if hasAppNANNDI() {
		// App-entitled sessions share this radio-wide cluster. If we inherited
		// an ownership marker from an older provider, relinquish it instead
		// of resetting nan0 out from under the app.
		plan = sessionPlan{}
		if marked {
			if err := clearSessionOwner(id); err != nil {
				return own, err
			}
		}
	}
	if plan.own {
		// Record ownership before START: a process killed during START must not
		// leave an unclaimable nan0. The exclusive provider lock is held here.
		if err := markSessionOwner(id, socketIdentity{}); err != nil {
			return own, err
		}
		own = true
	}
	if plan.reset {
		// An interrupted provider can leave old service handles and a live
		// cluster behind. Clear them before opening this provider's radio.
		if hasAppNANNDI() {
			return own, errors.New("cannot reset shared NAN interface while an app NDI exists")
		}
		if err := runHelper(ctx, "stop"); err != nil {
			return own, fmt.Errorf("reset abandoned NAN session: %w", err)
		}
	}
	output, err := helperOutput(ctx, "start")
	if err != nil {
		return own, nanStartupError(output, err)
	}
	if plan.own {
		currentSocket, err := nanControlSocketIdentity()
		if err != nil {
			return own, fmt.Errorf("started NAN control socket missing: %w", err)
		}
		if err := markSessionOwner(id, currentSocket); err != nil {
			return own, err
		}
	}
	if err := schedule.apply(ctx, own, runHelper); err != nil {
		return own, err
	}
	return own, nil
}

func releaseSharedSession(id meshid.Device, logger *zap.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	unlock, err := nancontrol.Lock(ctx)
	if err != nil {
		logger.Warn("NAN management cleanup lock failed", zap.Error(err))
		return
	}
	defer unlock()

	// A host-shell stop/start can replace nan0 while this provider is
	// running. Never stop an interface whose socket is no longer ours.
	current, socketErr := nanControlSocketIdentity()
	if errors.Is(socketErr, os.ErrNotExist) {
		if err := clearSessionOwner(id); err != nil {
			logger.Warn("NAN ownership marker removal failed", zap.Error(err))
		}
		return
	}
	if socketErr != nil {
		logger.Warn("NAN ownership check failed; preserving interface", zap.Error(socketErr))
		return
	}
	owned, ownerErr := sessionOwnerMatches(id, current)
	if ownerErr != nil || !owned {
		logger.Warn("NAN ownership changed; preserving interface", zap.Error(ownerErr))
		return
	}
	if hasAppNANNDI() {
		logger.Info("Preserving NAN interface for app-owned NDP sessions")
		if err := clearSessionOwner(id); err != nil {
			logger.Warn("NAN ownership marker removal failed", zap.Error(err))
		}
		return
	}
	if err := runCleanupHelper("stop"); err != nil {
		logger.Warn("NAN stop failed", zap.Error(err))
	} else if err := clearSessionOwner(id); err != nil {
		logger.Warn("NAN ownership marker removal failed", zap.Error(err))
	}
}

type nanResetAction uint8

const (
	resetNone nanResetAction = iota
	resetNDI
	resetOwnedSession
)

type nanRecovery struct {
	ownsSession, ndiReset, sessionReset bool
	retryAt                             map[string]time.Time
}

// rearmAfterStableAuthentication rearms private-interface recovery only after
// one neighbor has remained authenticated for a full minute. Transient
// handshakes and uninterrupted outages cannot renew the budget. Radio-wide
// management recovery remains limited to one attempt for the provider's lifetime.
//
// Only the current radio loop uses this state while its provider waits for it
// to finish; the provider chooses the next action after that loop has joined.
func (r *nanRecovery) rearmAfterStableAuthentication(now time.Time, links map[string]*radioLink) bool {
	if !r.ndiReset {
		return false
	}
	for _, link := range links {
		if link.healthy && !link.since.IsZero() && now.Sub(link.since) >= time.Minute {
			r.ndiReset = false
			return true
		}
	}
	return false
}

// canReset distinguishes the private NDI retry from the stronger evidence
// required to restart management. Once the NDI retry is spent, warm failures
// must leave the current epoch running so later peers can still recover it.
func (r nanRecovery) canReset(noRX bool) bool {
	return !r.ndiReset || (r.ownsSession && noRX && !r.sessionReset)
}

func (r nanRecovery) attempted() bool { return r.ndiReset || r.sessionReset }

func (r *nanRecovery) next(noRX bool) nanResetAction {
	if !r.ndiReset {
		r.ndiReset = true
		return resetNDI
	}
	if r.ownsSession && noRX && !r.sessionReset {
		r.sessionReset = true
		return resetOwnedSession
	}
	return resetNone
}

func restartOwnedNAN(ctx context.Context, id meshid.Device, schedule *nanSchedule) error {
	unlock, err := nancontrol.Lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if hasAppNANNDI() {
		return errors.New("cannot restart shared NAN interface while an app NDI exists")
	}
	current, err := nanControlSocketIdentity()
	if err != nil {
		return fmt.Errorf("NAN control socket before owned restart: %w", err)
	}
	owned, err := sessionOwnerMatches(id, current)
	if err != nil {
		return err
	}
	if !owned {
		return errors.New("NAN ownership changed before restart")
	}
	if err := runHelper(ctx, "stop"); err != nil {
		return fmt.Errorf("stop owned NAN interface: %w", err)
	}
	if err := markSessionOwner(id, socketIdentity{}); err != nil {
		return err
	}
	if err := runHelper(ctx, "start"); err != nil {
		return fmt.Errorf("restart owned NAN interface: %w", err)
	}
	current, err = nanControlSocketIdentity()
	if err != nil {
		return fmt.Errorf("NAN control socket after owned restart: %w", err)
	}
	if err := markSessionOwner(id, current); err != nil {
		return err
	}
	return schedule.apply(ctx, true, runHelper)
}

var appNANNDIPattern = regexp.MustCompile(`^wa[0-9a-f]{12}$`)

func hasAppNANNDI() bool {
	ifaces, err := net.Interfaces()
	if err != nil {
		// Preserve shared nan0 when we cannot establish that it is unused.
		return true
	}
	for _, iface := range ifaces {
		if appNANNDIPattern.MatchString(iface.Name) {
			return true
		}
	}
	return false
}

func (p Provider) runNDIEpoch(parent context.Context, id meshid.Device, logger *zap.Logger, recovery *nanRecovery) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	// The exclusive reservation and initial reclaim have established that this
	// private interface is unused. A helper can create it and then fail (or be
	// canceled) before returning, so arm cleanup before invoking interface_add.
	defer func() {
		if err := runCleanupHelper("ndi-remove", ndiName); err != nil {
			logger.Warn("NAN NDI removal failed", zap.Error(err))
		}
	}()
	// This helper command requires the image's firewall transaction to
	// succeed before creating wnanndi0. Older images must fail closed.
	if err := runHelper(ctx, "mesh-ndi-create"); err != nil {
		return err
	}
	ndi, err := netlink.LinkByName(ndiName)
	if err != nil {
		return err
	}
	self, err := underlayAddr(id)
	if err != nil {
		return err
	}
	addr, _ := netlink.ParseAddr(self.String() + "/16")
	if err = netlink.AddrReplace(ndi, addr); err != nil {
		return err
	}
	if err = netlink.LinkSetUp(ndi); err != nil {
		return err
	}
	peers := make(chan radioPeer, 8)
	health := make(chan radioHealth, 32)
	radioDone := make(chan error, 1)
	go func() {
		radioDone <- runRadio(ctx, id, peers, health, p.Selection, recovery, logger, p.Status, p.Limits)
	}()
	// runRadio drains NDPs before returning. Do not remove the NDI until then.
	defer func() { cancel(); <-radioDone }()
	type worker struct {
		peer   radioPeer
		cancel context.CancelFunc
		done   chan struct{}
	}
	running := map[radioWorkerKey]worker{}
	p.neighbors = &nanNeighborRefs{}
	var workers sync.WaitGroup
	defer func() {
		cancel()
		for _, w := range running {
			w.cancel()
		}
		workers.Wait()
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-radioDone:
			// The deferred cleanup still awaits the radio channel. Put the result
			// back, so a failing radio cannot deadlock provider shutdown.
			radioDone <- err
			return err
		case peer := <-peers:
			key := radioWorkerKey{peer.NMI, peer.ID, peer.Outgoing}
			if previous, ok := running[key]; ok {
				if previous.peer == peer {
					continue
				}
				// Ignore teardown for a superseded NDP incarnation.
				if peer.NDI == "" && peer.ID != "" && previous.peer.ID != peer.ID {
					continue
				}
				previous.cancel()
				<-previous.done
				delete(running, key)
			}
			if peer.NDI == "" || len(running) >= p.Limits.Effective("nan").Total || (p.Selection != nil && !p.Selection.AllowRadio(peer.Device, localmesh.RadioNAN)) {
				continue
			}
			peerCtx, peerCancel := context.WithCancel(ctx)
			done := make(chan struct{})
			running[key] = worker{peer, peerCancel, done}
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer close(done)
				defer peerCancel()
				err := p.attachPeer(peerCtx, id, peer, ndi, func(up bool, proofs retirementProofs) {
					select {
					case health <- radioHealth{Peer: peer, Up: up, Proofs: proofs}:
					case <-ctx.Done():
					}
				})
				if err != nil && peerCtx.Err() == nil && !peer.Lease.Retired() && !errors.Is(err, localmesh.ErrCarrierCapacityRetry) {
					logger.Warn("NAN peer session failed", zap.String("device", peer.Device.UUID().String()), zap.Error(err))
				}

			}()
		}
	}
}

func nanStartupError(output string, err error) error {
	// The helper reports this before changing the radio.
	const missing = "No NAN-capable parent interface is available"
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && strings.TrimSpace(output) == missing {
		return fmt.Errorf("%w: %s", localmesh.ErrNoCarrierHardware, missing)
	}
	return err
}

func absentNANStatus(output string, err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 1 && strings.TrimSpace(output) == "nan0 is not present"
}

// The process can be killed after creating its NDI but before its deferred
// cleanup runs. The provider lock is held here, and its private underlay
// address distinguishes that abandoned NDI from an interface made by a host
// shell user. Never remove an interface with another address.
func reclaimOwnedNDI(ctx context.Context, id meshid.Device) (bool, error) {
	link, err := netlink.LinkByName(ndiName)
	if _, absent := err.(netlink.LinkNotFoundError); absent {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return false, err
	}
	if !ownedNDIAddress(addrs, id) {
		return false, fmt.Errorf("NAN interface %s is already in use", ndiName)
	}
	if err := runHelper(ctx, "ndi-remove", ndiName); err != nil {
		return false, fmt.Errorf("remove abandoned NAN interface %s: %w", ndiName, err)
	}
	if _, err := netlink.LinkByName(ndiName); err == nil {
		return false, fmt.Errorf("abandoned NAN interface %s still exists after removal", ndiName)
	} else if _, absent := err.(netlink.LinkNotFoundError); !absent {
		return false, err
	}
	return true, nil
}

func ownedNDIAddress(addrs []netlink.Addr, id meshid.Device) bool {
	expected, err := underlayAddr(id)
	if err != nil {
		return false
	}
	return len(addrs) == 1 && addrs[0].IPNet != nil && addrs[0].IPNet.String() == expected.String()+"/16"
}

// underlayAddr derives the NAN underlay address from the last two bytes of
// the device UUID. The NAN single-NDI model needs distinct addresses for this
// host and its directly attached peers inside 10.89.0.0/16. Network/broadcast
// addresses stay reserved, and peer admission refuses colliding UUID suffixes.
func underlayAddr(id meshid.Device) (netip.Addr, error) {
	u := id.UUID()
	addr := netip.AddrFrom4([4]byte{10, 89, u[14], u[15]})
	if addr == netip.AddrFrom4([4]byte{10, 89, 0, 0}) || addr == netip.AddrFrom4([4]byte{10, 89, 255, 255}) {
		return netip.Addr{}, fmt.Errorf("device %s derives reserved NAN underlay address %s", id.UUID(), addr)
	}
	return addr, nil
}

// Must match WendyOS-Builder's wendy-nan.nft. Keep the mesh TPROXY
// routing bit (0x40000000) clear on packets sent from this socket.
const nanSocketMark = 0x10000000

func boundSocket(iface string) func(string, string, syscall.RawConn) error {
	return func(_, _ string, raw syscall.RawConn) error {
		var inner error
		err := raw.Control(func(fd uintptr) {
			inner = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, iface)
			if inner == nil {
				inner = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, nanSocketMark)
			}
		})
		if err != nil {
			return err
		}
		return inner
	}
}

func (p Provider) attachPeer(ctx context.Context, id meshid.Device, peer radioPeer, ndi netlink.Link, connected func(bool, retirementProofs)) error {
	defer connected(false, retirementProofs{})
	mac, err := net.ParseMAC(peer.NDI)
	if err != nil {
		return err
	}
	self, err := underlayAddr(id)
	if err != nil {
		return err
	}
	remote, err := underlayAddr(peer.Device)
	if err != nil {
		return err
	}
	neighbor := &netlink.Neigh{LinkIndex: ndi.Attrs().Index, IP: net.IP(remote.AsSlice()), HardwareAddr: mac, State: netlink.NUD_PERMANENT}
	releaseNeighbor, err := p.neighbors.acquire(neighbor)
	if err != nil {
		return err
	}
	defer releaseNeighbor()
	// Presence SSI proposes the full device principal and mesh scope. The
	// enrolled certificate pins that principal during this QUIC handshake.
	tlsConfig, err := p.Credentials.PeerTLSWithTickets(peer.Device, localmesh.LinkALPN, localmesh.LinkQUICSessionScope)
	if err != nil {
		return err
	}
	initiator := peer.Outgoing
	initiatorUUID := id.UUID()
	if !initiator {
		initiatorUUID = peer.Device.UUID()
	}
	port := 20000 + (int(initiatorUUID[14])<<8|int(initiatorUUID[15]))%40000
	localPort := 0
	if !initiator {
		localPort = port
	}
	lc := net.ListenConfig{Control: boundSocket(ndiName)}
	udp, err := lc.ListenPacket(ctx, "udp4", net.JoinHostPort(self.String(), strconv.Itoa(localPort)))
	if err != nil {
		return err
	}
	defer udp.Close()
	transport := &quic.Transport{Conn: udp}
	defer transport.Close()
	var conn *quic.Conn
	peer.Lease.Progress()
	if initiator {
		dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		conn, err = transport.Dial(dialCtx, &net.UDPAddr{IP: net.IP(remote.AsSlice()), Port: port}, tlsConfig, localmesh.QUICConfig())
	} else {
		listener, listenErr := transport.Listen(tlsConfig, localmesh.QUICConfig())
		if listenErr != nil {
			return listenErr
		}
		defer listener.Close()
		acceptCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		conn, err = listener.Accept(acceptCtx)
		cancel()
	}
	if err != nil {
		return fmt.Errorf("NAN QUIC peer %s: %w", peer.Device.UUID(), err)
	}
	defer conn.CloseWithError(0, "NAN path stopped")
	peer.Lease.Progress()
	proofs := retirementForSession(conn.ConnectionState().TLS, id, peer.Device)
	peer.Lease.ObserveReady(func() { connected(true, proofs) })
	return p.Node.AttachWithCost(localmesh.WithConnectionLease(localmesh.WithCarrier(ctx, "nan"), peer.Lease), peer.Device, conn, NANLinkCost)
}
