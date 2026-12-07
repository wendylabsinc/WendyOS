//go:build linux

package nanprovider

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/nancontrol"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshdiscovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

const ndiName = "wnanndi0"

type radioControl struct {
	conn *net.UnixConn
	dir  string
	mu   sync.Mutex
}

func openRadio() (*radioControl, error) {
	dir, err := os.MkdirTemp("/run", "wendy-nan-ctrl-")
	if err != nil {
		return nil, err
	}
	conn, err := net.DialUnix("unixgram", &net.UnixAddr{Name: filepath.Join(dir, "socket"), Net: "unixgram"}, &net.UnixAddr{Name: nanControlPath, Net: "unixgram"})
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return &radioControl{conn: conn, dir: dir}, nil
}
func (c *radioControl) close() { _ = c.conn.Close(); _ = os.RemoveAll(c.dir) }
func (c *radioControl) command(cmd string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.conn.Write([]byte(cmd)); err != nil {
		return "", err
	}
	buf := make([]byte, 8192)
	n, _, flags, _, err := c.conn.ReadMsgUnix(buf, nil)
	if err != nil {
		return "", err
	}
	if flags&unix.MSG_TRUNC != 0 {
		return "", fmt.Errorf("supplicant reply exceeds %d bytes", len(buf))
	}
	reply := strings.TrimSpace(string(buf[:n]))
	if strings.HasPrefix(reply, "FAIL") || reply == "UNKNOWN COMMAND" {
		return reply, fmt.Errorf("supplicant %s: %s", strings.Fields(cmd)[0], reply)
	}
	return reply, nil
}
func runHelper(ctx context.Context, args ...string) error {
	_, err := helperOutput(ctx, args...)
	return err
}

const nanHelperTimeout = 20 * time.Second

func helperOutput(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, nanHelperTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/sbin/wendyos-nan", args...)
	cmd.Env = append(os.Environ(), "WENDYOS_NAN_NDI_IFACE="+ndiName)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("wendyos-nan %v: %w: %s", args, err, out)
	}
	return string(out), nil
}

type radioPeer struct {
	Outgoing bool
	Lease    *localmesh.ConnectionLease
	Device   meshid.Device
	NMI      string
	NDI      string
	ID       string
}

func validNDPID(raw string) bool {
	id, err := strconv.Atoi(raw)
	return err == nil && id >= 1 && id <= 255
}

func validHandle(raw string) bool {
	id, err := strconv.ParseUint(raw, 10, 32)
	return err == nil && id > 0
}

const maxRadioAttempts = 128

type radioCandidate struct {
	device       meshid.Device
	handle       string
	seen         time.Time
	firstAttempt time.Time
	quickRetries int
	verifiedNDI  string
	faultAt      time.Time
	faultPending bool
}

func (c *radioCandidate) observe(peer meshid.Device, handle string, localNMI, peerNMI string, now time.Time) {
	if c.device != peer {
		c.quickRetries = 0
		c.verifiedNDI = ""
		c.faultAt = time.Time{}
		c.faultPending = false
		c.firstAttempt = now
		if localNMI == "" || localNMI >= strings.ToLower(peerNMI) {
			c.firstAttempt = now.Add(5*time.Second + rand.N(5*time.Second))
		}
	}
	c.device, c.handle, c.seen = peer, handle, now
}

// A Request can arrive without its transmitter address. Treat its initiator
// NDI as a hint about an old authenticated neighbor. Only fresh discovery
// provides the address for a new attempt.
func noteUnattributedRequest(ndi string, candidates map[string]radioCandidate, active map[string]*radioLink, now time.Time) {
	if !validMAC(ndi) {
		return
	}
	var match string
	for nmi, c := range candidates {
		if !strings.EqualFold(c.verifiedNDI, ndi) || now.Sub(c.seen) > time.Minute {
			continue
		}
		if match != "" {
			return
		}
		match = nmi
	}
	c, ok := candidates[match]
	if !ok || (!c.faultAt.IsZero() && now.Sub(c.faultAt) < time.Minute) {
		return
	}
	for _, link := range active {
		if link.peer.NMI == match && (link.healthy || link.draining || link.peer.NDI != "") {
			return
		}
	}
	c.faultAt, c.faultPending = now, true
	candidates[match] = c
}

func (c *radioCandidate) retryAfterDiscovery(now time.Time, nmi string, active map[string]*radioLink) bool {
	if !c.faultPending {
		return false
	}
	if now.Sub(c.faultAt) > 35*time.Second {
		c.faultPending = false
		return false
	}
	if hasRadioLink(nmi, active) {
		return false
	}
	c.faultPending = false
	return true
}

// A previously authenticated neighbor gets two early opportunities to rejoin.
// Give the two NMIs separate windows so a lost Request is less likely to
// leave both radios waiting for a Response from the other.
func (c *radioCandidate) retryDelay(localNMI, peerNMI string) time.Duration {
	if c.quickRetries == 0 {
		return 10*time.Second + rand.N(50*time.Second)
	}
	c.quickRetries--
	if localNMI == "" || localNMI >= strings.ToLower(peerNMI) {
		return 2*time.Second + rand.N(time.Second)
	}
	return 500*time.Millisecond + rand.N(time.Second)
}

func expireRadioBackoffs(retryAt map[string]time.Time, now time.Time) {
	for nmi, deadline := range retryAt {
		if !now.Before(deadline) {
			delete(retryAt, nmi)
		}
	}
}

func backOffRadioAttempt(retryAt map[string]time.Time, nmi string, now time.Time, delay time.Duration) {
	expireRadioBackoffs(retryAt, now)
	// Limit history even when many inbound peers fail during the backoff window.
	if _, exists := retryAt[nmi]; exists || len(retryAt) < maxRadioAttempts {
		retryAt[nmi] = now.Add(delay)
	}
}

// shouldInitiate checks eligibility after the initial discovery delay.
// A pending incoming path already owns the supplicant's setup for this peer.
func shouldInitiate(self, peer meshid.Device, nmi string, active map[string]*radioLink, retryAt map[string]time.Time, now time.Time, maxLinks int) bool {
	if self == peer || sameUnderlay(self, peer) ||
		!shouldConnect(nmi, peer, active, maxLinks) || len(retryAt) >= maxRadioAttempts || now.Before(retryAt[nmi]) {
		return false
	}
	return !hasRadioLink(nmi, active)
}

func hasRadioLink(nmi string, active map[string]*radioLink) bool {
	for _, link := range active {
		if link.peer.NMI == nmi {
			return true
		}
	}
	return false
}

func shouldAccept(self, peer meshid.Device, nmi string, active map[string]*radioLink, maxLinks int) bool {
	return peer != self && peer.Tenant() == self.Tenant() && !sameUnderlay(self, peer) && shouldConnect(nmi, peer, active, maxLinks)
}

// sameUnderlay reports two distinct devices whose last UUID bytes collide,
// which would give them the same NAN underlay address.
func sameUnderlay(a, b meshid.Device) bool {
	return a.UUID()[14] == b.UUID()[14] && a.UUID()[15] == b.UUID()[15]
}

func shouldConnect(nmi string, peer meshid.Device, active map[string]*radioLink, maxLinks int) bool {
	if !validMAC(nmi) {
		return false
	}
	if _, err := underlayAddr(peer); err != nil {
		return false
	}
	existingPeer := false
	for _, existing := range active {
		if existing.peer.NMI == nmi {
			existingPeer = true
			if existing.peer.Device != peer {
				return false
			}
			continue
		}
		// One NDI has one neighbour entry per address. A second NMI claiming
		// that address/device must not replace an incumbent before TLS.
		if sameUnderlay(existing.peer.Device, peer) {
			return false
		}
	}
	return existingPeer || len(active) < maxLinks
}

// NMI and NDI targets are individual six-byte addresses. They are passed
// verbatim to supplicant's colon-delimited hwaddr_aton control API; zero is
// its missing-parameter sentinel, not a usable target. Hex case is immaterial.
func validMAC(raw string) bool {
	mac, err := net.ParseMAC(raw)
	if err != nil || len(mac) != 6 || !strings.EqualFold(raw, mac.String()) || mac[0]&1 != 0 {
		return false
	}
	for _, octet := range mac {
		if octet != 0 {
			return true
		}
	}
	return false
}

func connectedPeer(v map[string]string, local string, active map[string]*radioLink, maxLinks int) (radioPeer, bool) {
	nmi := v["peer"]
	// CONNECTED must complete a request/response we admitted on our own NDI.
	// Discovery SSI alone cannot create a worker or overwrite its identity.
	_, link := radioEventLink(nmi, v["ndp_id"], active)
	if link == nil {
		return radioPeer{}, false
	}
	if (link.peer.ID != "" && link.peer.ID != v["ndp_id"]) ||
		(link.peer.NDI != "" && link.peer.NDI != v["peer_ndi"]) {
		return radioPeer{}, false
	}
	peer := link.peer.Device
	if v["local_ndi"] != local || !shouldConnect(nmi, peer, active, maxLinks) || !validNDPID(v["ndp_id"]) || !validMAC(v["peer_ndi"]) {
		return radioPeer{}, false
	}
	return radioPeer{Device: peer, NMI: nmi, NDI: v["peer_ndi"], ID: v["ndp_id"], Outgoing: link.peer.Outgoing, Lease: link.peer.Lease}, true
}

func disconnectedPeer(v map[string]string, local string, active map[string]*radioLink) (radioPeer, bool) {
	if v["local_ndi"] != "" && v["local_ndi"] != local {
		return radioPeer{}, false
	}
	_, link := radioEventLink(v["peer"], v["ndp_id"], active)
	if link == nil || !link.matchesDisconnect(v) {
		return radioPeer{}, false
	}
	p := link.peer
	p.NDI = ""
	return p, true
}

// Match the exact NDP incarnation. An ambiguous firmware event must never
// tear down a different path to the same peer.
func radioEventLink(nmi, id string, active map[string]*radioLink) (string, *radioLink) {
	var key string
	var found *radioLink
	for k, l := range active {
		if l.peer.NMI != nmi || l.peer.ID != id {
			continue
		}
		if found != nil {
			return "", nil
		}
		key, found = k, l
	}
	if found != nil {
		return key, found
	}
	for k, l := range active {
		if l.peer.NMI == nmi && l.peer.ID == "" {
			if found != nil {
				return "", nil
			}
			key, found = k, l
		}
	}
	return key, found
}

func radioPeerKey(p radioPeer, active map[string]*radioLink) string {
	for k, l := range active {
		if l.peer.NMI == p.NMI && l.peer.ID == p.ID && l.peer.Outgoing == p.Outgoing && l.peer.Lease == p.Lease {
			return k
		}
	}
	return ""
}

func waitForNANCluster(ctx context.Context, control radioCommander) (string, error) {
	const clusterTimeout = 15 * time.Second
	ctx, cancel := context.WithTimeout(ctx, clusterTimeout)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		status, err := control.command("NAN_STATUS")
		if err != nil {
			return "", fmt.Errorf("read NAN status: %w", err)
		}
		// Older supplicants may omit cluster_id. A reported all-zero ID
		// explicitly means the radio has not joined or started a cluster.
		if fields(status)["cluster_id"] != "00:00:00:00:00:00" {
			return status, nil
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("waiting for NAN cluster: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// runRadio runs all NDP responses on a persistent local control socket so it
// meets the firmware deadline. Discovery claims remain untrusted until QUIC TLS.
func runRadio(ctx context.Context, ident meshid.Device, connected chan<- radioPeer, health <-chan radioHealth, selection *localmesh.PeerSelection, sessionRecovery *nanRecovery, logger *zap.Logger, status func(localmesh.CarrierStatus), limits localmesh.CarrierLimits) error {
	control, err := openRadio()
	if err != nil {
		return err
	}
	defer control.close()
	// The management interface can exist only in nl80211. The supplicant
	// reports the address it uses for peer discovery in either case.
	nanStatus, err := waitForNANCluster(ctx, control)
	if err != nil {
		return err
	}
	capabilities := fields(nanStatus)
	matchOpenResponse := capabilities["open_response_match"] == "1"
	localNMI := strings.ToLower(capabilities["nmi"])
	if !validMAC(localNMI) {
		localNMI = ""
		logger.Warn("NAN management MAC unavailable; using a randomized initial delay")
	}
	events, err := openRadio()
	if err != nil {
		return err
	}
	defer events.close()
	if _, err = events.command("ATTACH"); err != nil {
		return err
	}
	_ = events.conn.SetDeadline(time.Time{})
	rawEvents := make(chan string, 128)
	readerDone := make(chan struct{})
	defer close(readerDone)
	go func() {
		defer close(rawEvents)
		buf := make([]byte, 16384)
		for {
			n, err := events.conn.Read(buf)
			if err != nil {
				return
			}
			select {
			case rawEvents <- string(buf[:n]):
			case <-readerDone:
				return
			}
		}
	}()
	iface, err := net.InterfaceByName(ndiName)
	if err != nil {
		return err
	}
	local := iface.HardwareAddr.String()
	defer drainRadio(control, rawEvents, local, "", logger)
	mesh := meshdiscovery.DefaultHint(ident.Tenant())
	ssi, err := encodePresence(presence{Device: ident, Mesh: &mesh})
	if err != nil {
		return err
	}
	// Permission changes update the socket receipt atomically with this snapshot.
	unlockManagement, err := nancontrol.Lock(ctx)
	if err != nil {
		return err
	}
	discovery, err := func() (*discoveryLease, error) {
		defer unlockManagement()
		socket, err := nanControlSocketIdentity()
		if err != nil {
			return nil, err
		}
		return startDiscovery(control, discoveryOwnerPath, ident, socket, ssi)
	}()
	if err != nil {
		return err
	}
	defer func() {
		if err := discovery.release(); err != nil {
			logger.Warn("NAN discovery cleanup failed", zap.Error(err))
		}
	}()
	pub, sub := discovery.publish, discovery.sub
	if status != nil {
		status(localmesh.CarrierStatus{Ready: true})
	}
	if sessionRecovery.retryAt == nil {
		sessionRecovery.retryAt = make(map[string]time.Time)
	}
	retryAt := sessionRecovery.retryAt
	active := map[string]*radioLink{}
	policy := localmesh.NewConnectionPolicy(ident, true, limits.Effective("nan"))
	maxLinks := policy.Limits().Total
	policy.SetCarrierCost(NANLinkCost)
	if selection != nil {
		policy.SetSnapshot(selection.Snapshot)
	}
	defer func() {
		for _, l := range active {
			l.peer.Lease.Release()
		}
	}()
	queue := &localmesh.CandidateQueue{}
	candidates := make(map[string]radioCandidate)
	markFailure := func(nmi string, now time.Time) {
		c, known := candidates[nmi]
		backOffRadioAttempt(retryAt, nmi, now, c.retryDelay(localNMI, nmi))
		if known {
			candidates[nmi] = c
		}
		queue.Failed(nmi, now)
	}
	tryCandidates := func() {
		var keys []string
		for nmi, c := range candidates {
			if time.Since(c.seen) > 60*time.Second {
				delete(candidates, nmi)
				continue
			}
			keys = append(keys, nmi)
		}
		var view localmesh.NodeSnapshot
		if selection != nil {
			view = selection.Snapshot()
		}
		for _, nmi := range queue.OrderPreferred(keys, time.Now(), view, func(key string) (meshid.Device, uint16) { return candidates[key].device, NANLinkCost }) {
			c := candidates[nmi]
			now := time.Now()
			if now.Before(c.firstAttempt) || !shouldInitiate(ident, c.device, nmi, active, retryAt, now, maxLinks) ||
				(selection != nil && !selection.AllowRadio(c.device, localmesh.RadioNAN)) {
				continue
			}
			lease := policy.ReservePreferred(nmi, c.device, true, "", queue.ReclaimEligible(nmi, now))
			if lease == nil {
				continue
			}
			request := fmt.Sprintf("NAN_NDP_REQUEST handle=%s ndi=%s peer_nmi=%s peer_id=%s ssi=%s", sub, ndiName, nmi, c.handle, ssi)
			if matchOpenResponse && validMAC(c.verifiedNDI) {
				request += " expected_peer_ndi=" + c.verifiedNDI
			}
			if _, err := control.command(request); err == nil {
				active[nmi] = &radioLink{peer: radioPeer{Device: c.device, NMI: nmi, Outgoing: true, Lease: lease}, since: time.Now()}
			} else {
				lease.Release()
				markFailure(nmi, time.Now())
			}
		}
	}
	lastProbe := time.Now()
	recovery := radioRecovery{}
	coldRecovery := coldNDPRecovery{}
	setupRecovery := ndpSetupRecovery{}
	warnedWarmRecovery := false
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	emit := func(p radioPeer) {
		select {
		case connected <- p:
		case <-ctx.Done():
		}
	}
	for {
		var raw string
		select {
		case <-ctx.Done():
			return ctx.Err()
		case h := <-health:
			if l := handleRadioHealth(h, active, queue, retryAt, time.Now(), emit); l != nil && h.Up {
				if c, ok := candidates[h.Peer.NMI]; ok && c.device == h.Peer.Device {
					c.quickRetries = 2
					c.verifiedNDI = h.Peer.NDI
					c.faultPending = false
					candidates[h.Peer.NMI] = c
				}
				if selection != nil {
					selection.Connected(h.Peer.Device, localmesh.RadioNAN)
				}
				if meshid.Compare(h.Peer.Device, ident) < 0 {
					recovery.hasLowerPeer = true
				}
			}
			continue
		case <-ticker.C:
			expireRadioBackoffs(retryAt, time.Now())
			for _, link := range active {
				if !link.draining && (selection == nil || selection.AllowRadio(link.peer.Device, localmesh.RadioNAN)) {
					continue
				}
				link.beginDrain(time.Now(), emit)
				if err := link.drainTick(time.Now(), control, local, logger); err != nil {
					return err
				}
			}
			anyHealthy := false
			for _, link := range active {
				anyHealthy = anyHealthy || link.healthy
			}
			now := time.Now()
			recovery.observe(now, anyHealthy)
			if sessionRecovery.rearmAfterStableAuthentication(now, active) {
				logger.Info("NAN private-interface recovery rearmed after stable authenticated connectivity")
			}
			if setupRecovery.ready(now, anyHealthy, recovery.authenticated) {
				allowed := sessionRecovery.canReset(false)
				logger.Warn("NAN initial data-path setup repeatedly failed", zap.Int("failed_owned_attempts", setupRecovery.failures), zap.Bool("private_reset_allowed", allowed))
				if allowed {
					return fmt.Errorf("NAN initial NDP setup failed: %w", errSoftNANRecovery)
				}
			}
			if recovery.expired(now) {
				if sessionRecovery.canReset(false) {
					return fmt.Errorf("NAN data recovery: repeated replacement NDPs without authenticated traffic: %w", errSoftNANRecovery)
				}
				if !warnedWarmRecovery {
					logger.Warn("NAN remains degraded after bounded soft recovery; preserving supplicant and Wi-Fi")
					warnedWarmRecovery = true
				}
			}
			if traffic, err := ndiTrafficSnapshot(); err == nil {
				coldRecovery.observe(now, traffic)
			}
			if coldRecovery.ready(now, anyHealthy) {
				logger.Warn("NAN connected repeatedly without an authenticated data path", zap.Int("paths_since_last_receive", coldRecovery.paths), zap.Bool("received_traffic", coldRecovery.hadRX), zap.Bool("soft_reset_allowed", sessionRecovery.canReset(!coldRecovery.hadRX)))
				if sessionRecovery.canReset(!coldRecovery.hadRX) {
					if !coldRecovery.hadRX {
						return fmt.Errorf("%w: %w", errSoftNANRecovery, errNoRXNANRecovery)
					}
					return errSoftNANRecovery
				}
			}
			if time.Since(lastProbe) >= 5*time.Second {
				if pong, err := control.command("PING"); err != nil || pong != "PONG" {
					return fmt.Errorf("NAN control connection lost: reply=%q err=%v", pong, err)
				}
				lastProbe = time.Now()
			}
			for _, link := range active {
				expireRadioLink(link, time.Now(), queue, selection, emit)
			}
			tryCandidates()
			continue
		case event, ok := <-rawEvents:
			if !ok {
				return fmt.Errorf("NAN event monitor closed")
			}
			raw = event
		}
		kind, v := parseEvent(raw)
		if strings.HasPrefix(kind, "NAN-NDP-") {
			logger.Info("NAN lifecycle event", zap.String("event", strings.TrimSpace(raw)))
		}
		switch kind {
		case "NAN-RECEIVE":
			if l := retiredLink(pub, v, active); l != nil {
				l.proofs = retirementProofs{}
				l.failed = false
				now := time.Now()
				l.beginDrain(now, emit)
				logger.Info("NAN peer confirmed retirement of its authenticated data path", zap.String("peer", l.peer.NMI))
				if err := l.drainTick(now, control, local, logger); err != nil {
					return err
				}
			}
		case "NAN-UNATTRIBUTED-REQUEST":
			noteUnattributedRequest(v["init_ndi"], candidates, active, time.Now())
		case "NAN-DISCOVERY-RESULT":
			if v["subscribe_id"] != sub {
				continue
			}
			peer, err := decodePresence(ident.Tenant(), mesh, v["ssi"])
			if err != nil || peer == ident {
				continue
			}
			if sameUnderlay(ident, peer) {
				logger.Warn("NAN underlay collision with peer", zap.String("peer", v["address"]), zap.String("device", peer.UUID().String()))
				continue
			}
			nmi := v["address"]
			if !validMAC(nmi) {
				continue
			}
			if selection != nil {
				selection.Seen(peer, localmesh.RadioNAN)
			}
			if !validHandle(v["publish_id"]) {
				continue
			}
			if candidate, exists := candidates[nmi]; exists || len(candidates) < maxRadioAttempts {
				now := time.Now()
				firstSighting := !exists || candidate.device != peer
				candidate.observe(peer, v["publish_id"], localNMI, nmi, now)
				retry := candidate.retryAfterDiscovery(now, nmi, active)
				if retry {
					delete(retryAt, nmi)
					logger.Debug("NAN rediscovered peer after an unattributed Request", zap.String("nmi", nmi))
				}
				candidates[nmi] = candidate
				if retry || (firstSighting && !now.Before(candidate.firstAttempt)) {
					tryCandidates()
				}
			}
		case "NAN-NDP-REQUEST":
			nmi := v["peer_nmi"]
			if v["publish_inst_id"] != pub {
				continue
			}
			peer, err := decodePresence(ident.Tenant(), mesh, v["ssi"])
			if err != nil || !validMAC(nmi) || !shouldAccept(ident, peer, nmi, active, maxLinks) {
				continue
			}
			if sameUnderlay(ident, peer) {
				logger.Warn("NAN underlay collision with peer", zap.String("peer", nmi), zap.String("device", peer.UUID().String()))
				continue
			}
			if !validMAC(v["init_ndi"]) {
				continue
			}
			if !validNDPID(v["ndp_id"]) {
				continue
			}
			if selection != nil {
				selection.Seen(peer, localmesh.RadioNAN)
				if !selection.AllowRadio(peer, localmesh.RadioNAN) {
					_, _ = control.command(fmt.Sprintf("NAN_NDP_RESPONSE reject peer_nmi=%s ndp_id=%s init_ndi=%s", nmi, v["ndp_id"], v["init_ndi"]))
					continue
				}
			}
			key := nmi + "/incoming/" + v["ndp_id"]
			if active[key] != nil {
				continue
			}
			lease := policy.ReservePreferred(key, peer, false, "", true)
			if lease == nil {
				_, _ = control.command(fmt.Sprintf("NAN_NDP_RESPONSE reject peer_nmi=%s ndp_id=%s init_ndi=%s", nmi, v["ndp_id"], v["init_ndi"]))
				continue
			}
			if _, err = control.command(fmt.Sprintf("NAN_NDP_RESPONSE accept handle=%s ndi=%s peer_nmi=%s ndp_id=%s init_ndi=%s ssi=%s", pub, ndiName, nmi, v["ndp_id"], v["init_ndi"], ssi)); err == nil {
				active[key] = &radioLink{peer: radioPeer{Device: peer, NMI: nmi, ID: v["ndp_id"], Lease: lease}, since: time.Now()}
			} else {
				lease.Release()
				markFailure(nmi, time.Now())
			}

		case "NAN-NDP-COUNTER-REQUEST":
			nmi := v["peer_nmi"]
			peer, err := decodePresence(ident.Tenant(), mesh, v["ssi"])
			link := active[nmi]
			if err != nil || link == nil || !link.peer.Outgoing || link.peer.Device != peer || link.healthy || link.peer.NDI != "" {
				continue
			}
			cmd, err := counterResponse(local, sub, ssi, v)
			if err != nil {
				continue
			}
			if _, err = control.command(cmd); err != nil {
				logger.Warn("NAN counter proposal confirmation failed", zap.Error(err))
			} else {
				link.peer.Lease.Progress()
				link.peer.ID = v["ndp_id"]
				logger.Info("NAN counter proposal confirmed", zap.String("peer", nmi), zap.String("ndp_id", v["ndp_id"]))
			}
		case "NAN-NDP-CONNECTED":
			p, ok := connectedPeer(v, local, active, maxLinks)
			if !ok {
				continue
			}
			key, link := radioEventLink(p.NMI, p.ID, active)
			if link == nil || link.draining {
				continue
			}
			if selection != nil && !selection.AllowRadio(p.Device, localmesh.RadioNAN) {
				if old := active[key]; old != nil && old.peer.NDI != "" {
					removed := old.peer
					removed.NDI = ""
					emit(removed)
				}
				active[key] = &radioLink{peer: p, since: time.Now(), draining: true}
				continue
			}
			if existing := active[key]; existing != nil && existing.peer == p {
				continue
			}
			p.Lease.Progress()
			active[key] = &radioLink{peer: p, since: time.Now()}
			recovery.connected()
			if traffic, err := ndiTrafficSnapshot(); err == nil {
				coldRecovery.connected(time.Now(), traffic)
			}
			emit(p)
		case "NAN-NDP-DISCONNECTED":
			now := time.Now()
			if announceRetirement(v, local, sub, active, candidates, control, now) {
				logger.Debug("NAN announced local retirement of an authenticated data path", zap.String("peer", v["peer"]))
			}
			if nmi := finishRadioDisconnect(v, local, active, &recovery, &setupRecovery, now, emit); nmi != "" {
				markFailure(nmi, now)
			}
		}
	}
}
