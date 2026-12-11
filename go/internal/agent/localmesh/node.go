package localmesh

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	quic "github.com/quic-go/quic-go"
	"github.com/wendylabsinc/WendyOS/go/babel"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshname"
	"github.com/wendylabsinc/wendy/go/internal/shared/revocation"
)

type nodePeer struct {
	haveBatches         bool // Immutable, authenticated carrier capability.
	babelConfirmed      bool // Actor-owned: this incarnation once had two-way Babel liveness.
	babelRetiring       bool // Actor-owned: expiry already signalled the existing lifetime owner.
	retire              chan struct{}
	retireOnce          sync.Once
	capacityRetire      atomic.Bool             // Local cause survives asynchronous owned cleanup.
	capacityLease       *ConnectionLease        // Immutable: signal-only publication to the owning provider.
	certificateLifetime linkCertificateLifetime // Actor-owned after registration.
	closeDiagnostic     sync.Once
	ingress             *nodeEvent // One actor-owned input; its reader awaits acknowledgement.

	assembler      IPAssembler
	id             babel.LinkID
	device         meshid.Device
	cost           uint16
	transport      string
	link           nodeLink
	tun            io.ReadWriteCloser
	pendingBundles sync.Map // fingerprints queued or being written on this link
	control        chan ControlMessage
	controlMu      sync.Mutex              // Serializes dequeue, idle pruning and skipped HAVEs.
	skippedHaves   map[string]*atomic.Bool // Retry notifications from the writer.
	controlOnce    sync.Once
	controlReady   chan struct{}
	done           chan struct{}
	sync           *Synchronizer
	replies        []ControlMessage
	replyBytes     int
	timestamp      *timestampReply

	controlCreditWanted  atomic.Bool // Actor arms only while announcements wait for output capacity.
	controlCreditPending atomic.Bool // At most one writer-to-actor notification per peer.
}

type nodeLink interface {
	io.Closer
	SendDatagram([]byte) error
	ReceiveDatagram(context.Context) ([]byte, error)
	WriteControl(ControlMessage) error
	ReadControl() (ControlMessage, error)
}

type quicNodeLink struct {
	conn      *quic.Conn
	stream    *quic.Stream
	sendIP    *carrierIPSender
	receiveIP int
	babelOut  chan []byte
}

func (l *quicNodeLink) Close() error { return l.conn.CloseWithError(0, "wendy net link ended") }
func (l *quicNodeLink) SendDatagram(data []byte) error {
	if l.babelOut == nil || len(data) == 0 || data[0] != PacketBabel {
		return l.sendIP.sendDatagram(data)
	}
	// The routing actor must stay free to process inbound Hellos and route changes.
	select {
	case l.babelOut <- bytes.Clone(data):
	default:
		l.sendIP.add(func(c *CarrierIPStats) {
			c.BabelBacklogDrops++
			c.BabelQueueDrops++
			c.QueueDrops++
		})
	}
	return nil
}

func (l *quicNodeLink) writeBabel(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case frame := <-l.babelOut:
			if err := l.sendIP.admitBabel(frame, l.conn.SendDatagram); err != nil {
				return err
			}
		}
	}
}
func (l *quicNodeLink) SendIP(id uint32, packet []byte) error { return l.sendIP.sendIP(id, packet) }
func (l *quicNodeLink) ipReceiveLimit() int                   { return l.receiveIP }
func (l *quicNodeLink) ReceiveDatagram(ctx context.Context) ([]byte, error) {
	return l.conn.ReceiveDatagram(ctx)
}
func (l *quicNodeLink) WriteControl(m ControlMessage) error  { return WriteControl(l.stream, m) }
func (l *quicNodeLink) ReadControl() (ControlMessage, error) { return ReadControl(l.stream) }

type nodeEvent struct {
	services      *[]ManifestService
	add           *nodePeer
	id            babel.LinkID
	remove        bool
	packet        []byte
	control       *ControlMessage
	controlResult chan error
	result        chan error
	timestamp     *timestampReply
	controlCredit *nodePeer
}

// Node serializes all Babel/directory mutations. Radio providers only establish
// authenticated QUIC connections and pass them to Attach; no NAN concepts appear
// in routing or service synchronization. Parallel links have distinct LinkIDs.
type Node struct {
	// operatorAgent is configured through SetOperatorAgent under gate.
	operatorAgent func(context.Context, net.Conn) error

	controlHub       *ControlHub
	Credentials      *Credentials
	kernel           PacketNetwork
	cache            *IdentityCache
	directory        *Directory
	bundleHints      *bundleHintCache
	store            *StateStore
	state            PersistentState
	routing          *Routing
	peers            map[babel.LinkID]*nodePeer
	events           chan nodeEvent
	ctx              context.Context
	cancel           context.CancelFunc
	started          time.Time
	routingClock     func() time.Duration // Internal clock injection; nil uses elapsed monotonic process time.
	nextLink         babel.LinkID
	capacityRetiring babel.LinkID // Actor-owned: one global-capacity retirement pending removal.
	advertisement    Manifest
	nameSource       func() string // callback is protected by gate; results are actor-owned
	publicationDirty bool
	nextPublication  time.Time
	view             atomic.Pointer[NodeSnapshot]
	gate             sync.RWMutex
	paused, stopped  bool
	forwardRoutes    []babel.Route
	diagnostics      carrierDiagnostics
	routeOrigins     map[RouteOrigin]bool
	routeInput       routeInput
	routeDiagnostics []routeTransition
	timestampWorkers chan struct{}

	capacityHoldRelease babel.LinkID               // Actor-owned: exact closing slot selected for actual new-peer demand.
	capacityHoldUntil   time.Duration              // Actor-owned: new-peer opportunity after actual capacity removal.
	capacityHoldPeers   map[meshid.Device]struct{} // Owned identities; recovery does not serve external demand.
}

func NewNode(parent context.Context, dir string, credentials *Credentials, name string, agentPort uint16, appEndpoints ...[]AppEndpoint) (*Node, error) {
	return newNode(parent, dir, credentials, name, agentPort, newHostNetwork, appEndpoints...)
}

// NewNodeWithNetwork runs the same authenticated router with a caller-owned
// packet backend. The node closes the backend when Run returns.
func NewNodeWithNetwork(parent context.Context, dir string, credentials *Credentials, name string, agentPort uint16, network PacketNetwork, appEndpoints ...[]AppEndpoint) (*Node, error) {
	if network == nil {
		return nil, errors.New("missing mesh packet network")
	}
	return newNode(parent, dir, credentials, name, agentPort, func(meshid.Device) (PacketNetwork, error) { return network, nil }, appEndpoints...)
}

func newNode(parent context.Context, dir string, credentials *Credentials, name string, agentPort uint16, createNetwork func(meshid.Device) (PacketNetwork, error), appEndpoints ...[]AppEndpoint) (*Node, error) {
	if credentials == nil || (agentPort == 0 && !credentials.Device.IsOperator()) {
		return nil, errors.New("missing wendy net credentials or agent port")
	}
	// A node alone does not own an app listener. The host supplies the
	// endpoints that have actually bound before starting carrier admission.
	endpoints := []AppEndpoint{}
	if len(appEndpoints) != 0 {
		endpoints = append(endpoints, appEndpoints[0]...)
	}
	if err := validateAppEndpoints(endpoints); err != nil {
		return nil, err
	}
	now := time.Now()
	derived, err := routerIDCandidate(credentials.Device)
	if err != nil {
		return nil, err
	}
	store, state, err := OpenDeviceStateStore(filepath.Join(dir, "routing-state.json"), credentials.Device, derived)
	if err != nil {
		return nil, err
	}
	cache, err := OpenIdentityCache(filepath.Join(dir, "identity-cache.json"), DefaultCacheLimits(), credentials.Verify, now)
	if err != nil {
		return nil, err
	}
	if _, err = cache.Put(credentials.Certificate.Certificate, now); err != nil {
		return nil, err
	}
	directory, err := NewDirectoryWithClock(credentials.Device.Tenant(), 1024, cache, time.Now)
	if err != nil {
		return nil, err
	}
	policy := credentials.CertificateTimePolicy()
	directory.certificateNow = func() time.Time { return policy.BaseTime(policy.WallTime()) }
	directory.certificateLeafTime = policy.LeafTimeAtBase
	kernel, err := createNetwork(credentials.Device)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	n := &Node{controlHub: NewControlHub(cache.Certificates()), Credentials: credentials, kernel: kernel, cache: cache, directory: directory, bundleHints: newBundleHintCache(), store: store, state: state, peers: map[babel.LinkID]*nodePeer{}, events: make(chan nodeEvent, 256), ctx: ctx, cancel: cancel, started: now,
		advertisement: Manifest{Version: ManifestVersionRoute, Device: credentials.Device.UUID(), Name: name, AgentPort: agentPort, AgentTransport: AgentMTLS, Platform: PlatformWendyOS, AppEndpoints: endpoints},
		diagnostics:   carrierDiagnostics{enabled: os.Getenv("WENDY_NET_CARRIER_DIAGNOSTICS") == "1"},
	}
	if credentials.Device.IsOperator() {
		n.advertisement.Device = [16]byte{}
		n.advertisement.Owner = &OperatorOwner{Principal: credentials.Device.Principal(), Instance: credentials.Device.UUID()}
		n.advertisement.AgentPort = 0
		n.advertisement.AgentTransport = ""
		n.advertisement.Platform = ""
		n.advertisement.AppEndpoints = []AppEndpoint{}
	}
	ok := false
	defer func() {
		if !ok {
			cancel()
			_ = kernel.Close()
		}
	}()
	if err = directory.SetPersistence(state.Receipts, func(receipts []DirectoryReceipt) error {
		next := n.state
		next.Receipts = receipts
		if err := n.store.Save(next); err != nil {
			return err
		}
		n.state = next
		return nil
	}, now); err != nil {
		return nil, err
	}
	// Old foreign receipts used wall-time expiry. They cannot be converted into
	// a fresh monotonic ten-duration lease on restart. Keep the validated own
	// revision/Babel state, and omit only these obsolete receipts on the next
	// normal checkpoint; new foreign watermarks live solely in this mesh epoch.
	n.state.Receipts = nil
	// Neighbor authentication admits a link, not its routing claims. Every
	// finite remote route needs the origin's current signed address/ID/sequence
	// binding. step snapshots that policy before entering the Babel engine.
	// Physical Lite USB attachments are limited by the host's attached ports.
	// The Node enforces the shared limit for network-discovered connections.
	config := babel.Config{MaxLinks: math.MaxInt, RouterID: babel.RouterID(state.RouterID), HelloInterval: time.Second, UpdateInterval: 16 * time.Second, AdvertiseLocalRoute: n.advertiseLocalRoute, AcceptRoute: func(_ babel.RouterID, prefix netip.Prefix) bool {
		return admittedPrefix(prefix)
	}, AcceptRouteUpdate: func(origin babel.RouterID, prefix netip.Prefix, seqno uint16) bool {
		return n.routeOrigins[RouteOrigin{Prefix: prefix, RouterID: origin, Seqno: seqno}]
	}}
	n.routing, err = NewRouting(config, state.Babel, n)
	if err != nil {
		return nil, err
	}
	if state.Babel != nil {
		n.nextLink = state.Babel.LastLink
	}
	n.controlHub.manifestServices = func(services []ManifestService) error {
		if err := CheckManifestServices(services); err != nil {
			return err
		}
		return n.request(n.ctx, nodeEvent{services: &services})
	}
	n.view.Store(&NodeSnapshot{})
	ok = true
	return n, nil
}

func (n *Node) ControlHub() *ControlHub { return n.controlHub }

// SetNameSource supplies the current friendly device label. The node reads it
// at startup and on its existing maintenance tick, so a live rename is signed
// without restarting carriers. The source must be bounded and nonblocking.
func (n *Node) SetNameSource(source func() string) {
	n.gate.Lock()
	defer n.gate.Unlock()
	n.nameSource = source
}

// refreshName runs only in the node's serialized actor. Publication uses the
// same durable revision and coalescing gate as service and route changes.
func (n *Node) refreshName() error {
	n.gate.RLock()
	source := n.nameSource
	n.gate.RUnlock()
	if source == nil {
		return nil
	}
	name := source()
	if name != "" {
		var valid bool
		name, valid = meshname.FriendlyLabel(name)
		if !valid {
			return nil
		}
	}
	if name == n.advertisement.Name {
		return nil
	}
	previous := n.advertisement.Name
	n.advertisement.Name = name
	// Before the initial Babel checkpoint, the first route publication will
	// sign the name together with the address claim.
	if n.state.Babel == nil {
		return nil
	}
	if err := n.publish(); err != nil {
		n.advertisement.Name = previous
		return err
	}
	return nil
}

func (n *Node) Snapshot() NodeSnapshot {
	v := n.view.Load()
	if v == nil {
		return NodeSnapshot{}
	}
	out := *v
	out.Links = append([]PeerLink(nil), v.Links...)
	for i := range out.Links {
		if a := out.Links[i].assembler; a != nil {
			stats := a.Snapshot()
			out.Links[i].Reassembly = &stats
		}
		if carrier := out.Links[i].carrier; carrier != nil {
			stats := carrier.snapshot()
			out.Links[i].CarrierIP = &stats
		}
		if q := out.Links[i].queue; q != nil {
			stats := q.snapshot()
			out.Links[i].SendQueue = &stats
		}
	}
	out.Routes = append([]babel.Route(nil), v.Routes...)
	if v.ForwardingRoutes != nil {
		out.ForwardingRoutes = append([]babel.Route{}, v.ForwardingRoutes...)
	}
	out.RouteProofs = make(map[RouteOrigin]RouteProof, len(v.RouteProofs))
	for origin, proof := range v.RouteProofs {
		out.RouteProofs[origin] = proof
	}
	out.RouteAuthorizations = make(map[RouteOrigin]bool, len(v.RouteAuthorizations))
	for origin, authorized := range v.RouteAuthorizations {
		out.RouteAuthorizations[origin] = authorized
	}
	out.Devices = append([]Manifest(nil), v.Devices...)
	for i := range out.Devices {
		out.Devices[i] = cloneManifest(out.Devices[i])
	}
	return out
}

// HasCheaperLink lets an expensive carrier yield only to a cheaper authenticated
// neighbour that is actually forwarding its authorized route. It reads the
// immutable event-loop snapshot and does not block route processing.
func (n *Node) HasCheaperLink(device meshid.Device, cost uint16) bool {
	v := n.view.Load()
	return v != nil && v.HasCheaperLink(device, cost)
}

func (n *Node) refresh() {
	now := time.Now()
	if n.diagnostics.enabled {
		n.diagnostics.emit(now, n.Credentials.Device, n.peers, logCarrierDiagnostic)
	}
	devices, proofs := n.directory.SnapshotWithRoutes(now)
	routing := n.routing.Snapshot()
	n.retireExpiredBabelPeers(routing)
	links := make([]PeerLink, 0, len(n.peers))
	for _, p := range n.peers {
		link := PeerLink{ID: p.id, Device: p.device, Cost: p.cost, Transport: p.transport, Retiring: p.retiring(), assembler: &p.assembler}
		if carrier, ok := p.link.(*quicNodeLink); ok {
			link.carrier = carrier.sendIP
		}
		switch stream := p.link.(type) {
		case *streamNodeLink:
			link.queue = stream.ipPackets
		case *operatorRouterNodeLink:
			link.InterfaceCarrier = stream.interfaceCarrier
		}
		links = append(links, link)
	}
	sort.Slice(links, func(i, j int) bool {
		if links[i].Device == links[j].Device {
			return links[i].Cost < links[j].Cost
		}
		return meshid.Compare(links[i].Device, links[j].Device) < 0
	})
	authorizations := make(map[RouteOrigin]bool, len(proofs))
	for origin := range proofs {
		authorizations[origin] = true
	}
	markForwardingReady(links, routing, n.forwardRoutes, authorizations)
	for i := range links {
		if p := n.peers[links[i].ID]; p != nil && p.retiring() {
			// Retirement is terminal for this incarnation, even while its owned
			// transport closer is waiting to finish.
			links[i].ForwardingReady = false
		}
	}
	n.diagnostics.emitWarm(now, n.Credentials.Device, links, routing, proofs, n.routing.HasUsableOriginOnLink, logWarmCarrierDiagnostic)
	n.view.Store(&NodeSnapshot{Self: n.Credentials.Device, CapturedAt: now, Peers: len(n.peers), Links: links, Devices: devices, Routes: routing.Routes, ForwardingRoutes: append([]babel.Route{}, n.forwardRoutes...), RouteAuthorizations: authorizations, RouteProofs: proofs})
}

func (n *Node) Run() error {
	defer n.cancel()
	defer func() {
		_ = n.Stop()
		for _, p := range n.peers {
			if p.sync != nil {
				p.sync.Close()
			}
			_ = p.link.Close()
		}
		_ = n.kernel.Close()
		_ = n.cache.Flush(time.Now())
	}()
	if err := n.refreshName(); err != nil {
		return err
	}
	// NetworkManager can race dummy creation before its unmanaged-device policy
	// takes effect. Verify the base state once before originating Babel routes,
	// then keep repairing it as the agent runs.
	if err := n.kernel.ReconcileBase(); err != nil {
		return err
	}
	if err := n.step(babel.Originate{Prefix: netip.PrefixFrom(n.Credentials.Device.MeshAddress(), 128)}); err != nil {
		return err
	}
	timer := time.NewTimer(time.Millisecond)
	defer timer.Stop()
	maintenance := time.NewTicker(time.Second)
	defer maintenance.Stop()
	for {
		delay := time.Second
		if deadline, ok := n.routing.NextDeadline(); ok {
			delay = max(time.Millisecond, deadline-time.Since(n.started))
		}
		if due := n.publicationDeadline(); !due.IsZero() {
			delay = min(delay, max(time.Millisecond, time.Until(due)))
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(delay)
		select {
		case <-n.ctx.Done():
			return n.ctx.Err()
		case <-timer.C:
			if due := n.publicationDeadline(); !due.IsZero() && !time.Now().Before(due) {
				if err := n.publish(); err != nil {
					return err
				}
			}
			if err := n.step(babel.Tick{}); err != nil {
				return err
			}
		case <-maintenance.C:
			if err := n.revalidatePeerCertificates(time.Now()); err != nil {
				return err
			}
			n.sweepAnnouncements(time.Now())
			n.retireExpiredCertificatePeers()
			if err := n.refreshName(); err != nil {
				return err
			}
			n.gate.Lock()
			err := n.kernel.ReconcileBase()
			n.gate.Unlock()
			if err != nil {
				return err
			}
			n.refresh()
			if err := n.step(babel.Tick{}); err != nil {
				return err
			}
			for _, p := range n.peers {
				n.flushReplies(p)
				if err := n.continueIngress(p); err != nil {
					return err
				}
				n.pumpTimestamp(p)
				if p.sync == nil {
					continue
				}
				if err := n.maintainDirectory(p); err != nil {
					return err
				}
			}
		case event := <-n.events:
			err := n.handle(event)
			if event.result != nil {
				event.result <- err
			}
			if err != nil && event.result == nil {
				return err
			}
			if errors.Is(err, babel.ErrStopped) {
				return err
			}
		}
	}
}

func (n *Node) routingElapsed() time.Duration {
	if n.routingClock != nil {
		return n.routingClock()
	}
	return time.Since(n.started)
}

func (n *Node) step(event babel.Event) error {
	previousInput := n.routeInput
	n.routeInput = describeRouteInput(event)
	defer func() { n.routeInput = previousInput }()
	n.routeOrigins = n.directory.RouteAuthorizations(time.Now())
	if err := n.routing.Step(n.routingElapsed(), event); err != nil {
		return errors.Join(babel.ErrStopped, err)
	}
	// Both exact tuples remain independently authorized until a real usable
	// replacement candidate exists. Retiring the old proof then cannot publish
	// an intermediate unreachable route during this same actor transaction.
	promoted := false
	for _, origin := range n.directory.PendingRouteHandoffs(time.Now()) {
		if n.routing.HasUsableOrigin(origin) && n.directory.CompleteRouteHandoff(origin, time.Now()) {
			promoted = true
		}
	}
	if promoted {
		n.routeOrigins = n.directory.RouteAuthorizations(time.Now())
		if err := n.routing.Step(n.routingElapsed(), babel.Tick{}); err != nil {
			return errors.Join(babel.ErrStopped, err)
		}
	}
	n.refresh()
	return nil
}
func (n *Node) handle(e nodeEvent) error {
	if e.services != nil {
		previous := n.advertisement.Services
		n.advertisement.Services = cloneServices(*e.services)
		if err := n.publish(); err != nil {
			// The caller retains its previous intent when publication fails.
			// Do not let a later renewal publish this rejected replacement.
			n.advertisement.Services = previous
			return err
		}
		return nil
	}
	if e.add != nil {
		if e.add.certificateLifetime.expired(n.certificateClocks()) {
			return errors.New("wendy net link certificate expired before registration")
		}
		if e.add.device == n.Credentials.Device {
			return errors.New("self link")
		}
		newPeer := true
		if _, recovering := n.capacityHoldPeers[e.add.device]; recovering {
			newPeer = false
		}
		networkLinks := 0
		for _, p := range n.peers {
			if p.device == e.add.device {
				newPeer = false
			}
			if p.transport != CarrierLiteUSB {
				networkLinks++
			}
		}
		if e.add.transport != CarrierLiteUSB && n.capacityHoldActive() {
			// A normal retry must observe current liveness/proof state before
			// classifying an incoming carrier as dispensable redundancy.
			if err := n.step(babel.Tick{}); err != nil {
				return err
			}
			if view := n.view.Load(); networkLinks >= 63 && view != nil && view.HasOtherForwardingLink(e.add.device, 0) {
				return ErrCarrierCapacityRetry
			}
		}
		if e.add.transport != CarrierLiteUSB && networkLinks >= 64 {
			// Refresh elapsed liveness and the verified proof projection before
			// deciding whether any existing incarnation is safely redundant.
			if err := n.step(babel.Tick{}); err != nil {
				return err
			}
			if n.reclaimGlobalRedundancy(e.add.device) {
				return ErrCarrierCapacityRetry
			}
			return errors.New("Wendy Net connection limit reached")
		}
		n.nextLink++
		e.add.id = n.nextLink
		tun, err := n.kernel.AddPeer(e.add.id, e.add.device)
		if err != nil {
			return err
		}
		e.add.tun = tun
		n.peers[e.add.id] = e.add

		// Both ends derive the same complementary pair from the full UUIDs.
		local, peer, err := meshid.LinkLocalAddresses(n.Credentials.Device, e.add.device)
		if err != nil {
			return err
		}
		if err = n.step(babel.AddLink{Link: babelLinkForPeer(e.add, local, peer)}); err != nil {
			return err
		}
		// Seed after Babel setup, which can publish a newer local proof.
		now := time.Now()
		e.add.sync = NewSynchronizer(n.directory, n.cache, n.controlHub.Announcements())
		e.add.sync.haveBatches = e.add.haveBatches
		e.add.sync.seedAnnouncements(n.Credentials.Device.Key(), now)
		n.flushAnnouncements(e.add, now)
		if newPeer && e.add.transport != CarrierLiteUSB {
			// The slot actually admitted a distinct peer. Failed setup or an
			// old standby's deferred retry must never consume this opportunity.
			n.capacityHoldUntil = 0
			n.capacityHoldRelease = 0
			n.capacityHoldPeers = nil
		}
		return nil
	}
	p := n.peers[e.id]
	if p == nil {
		return nil
	}
	if e.remove {
		capacityRelease := n.capacityHoldRelease == e.id
		p.sync.Close()
		if err := n.step(babel.RemoveLink{ID: e.id}); err != nil {
			return err
		}
		close(p.done)
		delete(n.peers, e.id)
		_ = n.kernel.RemovePeer(e.id)
		if n.capacityRetiring == e.id {
			n.capacityRetiring = 0
		}
		if capacityRelease {
			n.capacityHoldRelease = 0
			n.capacityHoldUntil = n.routingElapsed() + FailedConnectPenalty
		}
		n.refresh()
		return nil
	}
	if e.controlCredit != nil {
		if e.controlCredit != p {
			return nil
		}
		p.controlCreditPending.Store(false)
		if p.retiring() {
			return nil
		}
		// Solicited responses and blocked ingress retain priority over new
		// announcements, just as they do on the maintenance path.
		n.flushReplies(p)
		if err := n.continueIngress(p); err != nil {
			return err
		}
		n.pumpTimestamp(p)
		if p.sync != nil {
			n.flushAnnouncements(p, time.Now())
		}
		return nil
	}
	if e.packet != nil {
		if p.retiring() {
			// Packets queued before cancellation cannot revive a closing link.
			return nil
		}
		return n.step(babel.Receive{ID: e.id, Packet: e.packet})
	}
	if e.timestamp != nil {
		if p.timestamp != nil && p.timestamp.id == e.timestamp.id {
			p.timestamp = e.timestamp
			n.pumpTimestamp(p)
		}
		return nil
	}
	if e.control != nil {
		return n.admitIngress(p, e)
	}
	return nil
}

func (n *Node) handleControl(p *nodePeer, control *ControlMessage) error {
	if !knownControlKind(control.Kind) {
		return nil
	}
	if control.Kind == "time" {
		n.timestampControl(p, control.Time)
		return nil
	}

	previousOrigins := n.routeOrigins
	replies, changed, err := p.sync.Receive(*control, time.Now(), directoryResponseSlots(p))
	if errors.Is(err, ErrControlBackpressure) {
		return err
	}
	queued := err == nil && n.queueReplies(p, replies)
	if handoffErr := n.afterDirectoryChanges(p, changed, previousOrigins, "carrier"); handoffErr != nil {
		return handoffErr
	}
	if err != nil {
		n.closePeer(p, "directory-control", err)
		return nil
	}
	if !queued {
		n.closePeer(p, "directory-control-queue", errors.New("directory reply reserve full"))
		return nil
	}
	if len(changed) == 0 {
		n.refresh()
	}
	return nil
}

func (n *Node) maintainDirectory(p *nodePeer) error {
	previousOrigins := n.routeOrigins
	replies, changed, err := p.sync.ContinueCertificates(time.Now(), directoryResponseSlots(p))
	queued := err == nil && n.queueReplies(p, replies)
	if handoffErr := n.afterDirectoryChanges(p, changed, previousOrigins, "certificate-repair"); handoffErr != nil {
		return handoffErr
	}
	if err != nil {
		n.closePeer(p, "directory-maintenance", err)
		return nil
	}
	if !queued {
		n.closePeer(p, "directory-maintenance-queue", errors.New("directory reply reserve full"))
		return nil
	}
	n.flushAnnouncements(p, time.Now())
	return nil
}

// Every successful admission path, including deferred certificate completion,
// uses the same routing handoff and immediate refresh behavior.
func (n *Node) afterDirectoryChanges(p *nodePeer, changed []SignedManifest, previousOrigins map[RouteOrigin]bool, source string) error {
	now := time.Now()
	for _, record := range changed {
		n.logAdmission(record, source, now)
	}
	// Reevaluate withdrawal immediately. A new verified route tuple also asks
	// neighbours for their actual current Babel advertisement, instead of waiting
	// for a periodic update that may have preceded this reliable proof.
	if len(changed) != 0 {
		for id, dest := range n.peers {
			if id != p.id && dest.sync != nil {
				for _, record := range changed {
					dest.sync.markAnnouncement(record, now)
				}
				n.flushAnnouncements(dest, now)
			}
		}
		if err := n.step(babel.Tick{}); err != nil {
			return err
		}
		for _, record := range changed {
			manifest, err := DecodeManifest(record.Body)
			if err != nil || manifest.Withdraw || manifest.Route == nil || previousOrigins[*manifest.Route] || !n.routeOrigins[*manifest.Route] || n.routing.HasUsableOrigin(*manifest.Route) {
				continue
			}
			if err := n.step(babel.RefreshRoute{Prefix: manifest.Route.Prefix}); err != nil {
				return err
			}
		}
		return nil
	}
	return nil
}

func (n *Node) flushAnnouncements(p *nodePeer, now time.Time) {
	if len(p.sync.pendingAnnouncements) == 0 {
		p.controlCreditWanted.Store(false)
		return
	}
	n.flushReplies(p)
	waitingForCredit := len(p.replies) != 0
	if !waitingForCredit {
		// The actor is the sole producer. The writer can only free slots
		// between measuring this budget and enqueueing the announcements.
		slots := cap(p.control) - len(p.control)
		messages := p.sync.drainAnnouncements(now, slots)
		waitingForCredit = len(messages) == slots
		n.queue(p, messages)
	}
	// Remember exhaustion of the measured budget, even when the writer has
	// already freed more slots. Queued frames can also release credit for a
	// multi-frame announcement that did not fit the original free prefix.
	if len(p.sync.pendingAnnouncements) != 0 && (waitingForCredit || len(p.control) != 0) {
		p.controlCreditWanted.Store(true)
		// Cover a writer dequeue racing the arm. Identity-only deferrals
		// with free capacity remain on maintenance and cannot self-wake.
		if waitingForCredit && len(p.control) < cap(p.control) {
			n.signalControlCredit(p)
		}
	} else {
		p.controlCreditWanted.Store(false)
	}
}

// signalControlCredit never blocks the writer behind the actor. A full event
// queue leaves the request armed for the next dequeue or maintenance tick.
func (n *Node) signalControlCredit(p *nodePeer) {
	if !p.controlCreditWanted.Load() || !p.controlCreditWanted.Swap(false) {
		return
	}
	if !p.controlCreditPending.CompareAndSwap(false, true) {
		return
	}
	select {
	case n.events <- nodeEvent{id: p.id, controlCredit: p}:
	default:
		p.controlCreditPending.Store(false)
		p.controlCreditWanted.Store(true)
	}
}

func (n *Node) writePeerControl(p *nodePeer, m ControlMessage) error {
	now := time.Now()
	var keep bool
	m, keep = n.prepareHaveBatch(p, m, now, func(entry ControlMessage) {
		p.controlMu.Lock()
		p.rememberSkippedHave(entry, now)
		p.controlMu.Unlock()
	})
	if !keep {
		return nil
	}
	if !n.controlEligible(p, m, now) {
		if m.pendingHave {
			p.controlMu.Lock()
			p.rememberSkippedHave(m, now)
			p.controlMu.Unlock()
		}
		return nil
	}
	if m.Kind == "bundle" {
		// Clear the original queued token even if normalization changes bytes
		// or current trust makes this queued repair ineligible.
		original := Fingerprint(m.Bundle)
		defer p.pendingBundles.Delete(original)
	}
	if m.Kind == "bundle" {
		// A leaf receives a whole chain instead of certificate hints. The
		// queued leaf only names a principal to look up; current cache trust
		// supplies the actual bytes, including after same-key renewal.
		if n.cache == nil || len(m.Bundle) == 0 {
			return nil
		}
		leaf, err := x509.ParseCertificate(m.Bundle[0])
		if err != nil {
			return nil
		}
		device, err := meshid.PeerFromCert(leaf)
		if err != nil {
			return nil
		}
		chain, _, ok := n.cache.Get(device.Principal(), time.Now())
		if !ok {
			return nil
		}
		m.Bundle = chain
	}
	if m.Kind == "certificate" && m.Certificate != nil && m.Certificate.Chain != nil {
		// Chain hints can wait behind a slow write across renewal too.
		// Keep content-addressed requests/chunks independent, but name
		// only the principal's current trusted chain in a new hint.
		if n.cache == nil {
			return nil
		}
		principal := m.Certificate.Chain.Principal
		var chain [][]byte
		var ok bool
		if identity, err := meshid.PeerFromPrincipal(principal); err == nil && identity.IsOperator() {
			chain, _, ok = n.cache.verifiedDescription(*m.Certificate.Chain, time.Now())
		} else {
			chain, _, ok = n.cache.Get(principal, time.Now())
		}
		if !ok {
			return nil
		}
		m.Certificate = DescribeCertificates(principal, chain)
		if m.Certificate == nil {
			return nil
		}
	}
	if m.Kind == "manifest" {
		if m.Manifest == nil || n.directory == nil {
			return nil
		}
		if _, ok := n.directory.CurrentRecordChain(*m.Manifest, time.Now()); !ok {
			return nil
		}
	}
	if err := p.link.WriteControl(m); err != nil {
		return err
	}
	if m.Kind == "bundle" {
		n.bundleHints.Written(p.device, m.Bundle, time.Now())
	}
	return nil
}

func (n *Node) queue(p *nodePeer, messages []ControlMessage) {
	n.flushReplies(p)
	if len(p.replies) != 0 {
		return
	}
	for _, m := range messages {
		now := time.Now()
		var keep bool
		m, keep = n.prepareHaveBatch(p, m, now, func(entry ControlMessage) {
			if entry.pendingHave && !entry.Expired(now) {
				p.sync.retryAnnouncement(entry.origin, entry.canceled, now)
			}
		})
		if !keep {
			continue
		}
		if !n.controlEligible(p, m, now) {
			if m.pendingHave && !m.Expired(now) {
				p.sync.retryAnnouncement(m.origin, m.canceled, now)
			}
			continue
		}
		// A leaf can request an identity again while its large certificate
		// bundle is still crossing BLE. Keep one queued/in-flight copy, so
		// cache repair cannot accumulate duplicate bundles ahead of IP.
		if m.Kind == "bundle" {
			if _, pending := p.pendingBundles.LoadOrStore(Fingerprint(m.Bundle), struct{}{}); pending {
				continue
			}
		}
		select {
		case p.control <- m:
			p.wakeControl()
		default:
			if m.Kind == "bundle" {
				p.pendingBundles.Delete(Fingerprint(m.Bundle))
			}
		}
	}
}

// The common lease is renewed relative to the most recent successful edit,
// not a boot-anchored ticker that could re-sign freshly published state.
func (n *Node) publicationDeadline() time.Time {
	if n.nextPublication.IsZero() || n.publicationDirty {
		return n.nextPublication
	}
	return n.nextPublication.Add(5*time.Minute - time.Second)
}

func (n *Node) publish() error {
	if time.Now().Before(n.nextPublication) {
		n.publicationDirty = true
		return nil
	}
	principal := n.Credentials.Device.Principal()
	if _, _, ok := n.cache.Get(principal, time.Now()); !ok {
		if _, err := n.cache.Put(n.Credentials.Certificate.Certificate, time.Now()); err != nil {
			return err
		}
	}
	if n.state.Revision == ^uint64(0) {
		return errors.New("origin revision exhausted")
	}
	n.state.Revision++
	if err := n.store.Save(n.state); err != nil {
		return err
	}
	m := n.advertisement
	now := time.Now()
	if n.state.Babel == nil {
		return errors.New("route announcement requires a persisted Babel checkpoint")
	}
	m.Route = &RouteOrigin{Prefix: netip.PrefixFrom(n.Credentials.Device.MeshAddress(), 128), RouterID: babel.RouterID(n.state.RouterID), Seqno: n.state.Babel.Seqno}
	m.Revision = n.state.Revision
	// Publication dates remain inside our signing leaf window, independently
	// of receiver-relative liveness. The local boot anchor is virtual: it does
	// not set UTC, and peer timestamps never choose this clock.
	policy := n.Credentials.CertificateTimePolicy()
	issued := policy.BaseTime(policy.WallTime())
	leaf, err := x509.ParseCertificate(n.Credentials.Certificate.Certificate[0])
	if err != nil {
		return err
	}
	if leaf.NotBefore.After(issued) {
		issued = leaf.NotBefore
	}
	m.Issued = issued.UnixMilli()
	// Other operator installations share this principal but may use different
	// certificates. Only our actual signing chain determines our origin lease.
	identity, err := n.Credentials.Verify(n.Credentials.Certificate.Certificate, now)
	if err != nil {
		return err
	}
	n.cache.rememberCertificates(n.Credentials.Certificate.Certificate, identity.NotAfter, now)
	m.Expires = min(issued.Add(MaxLease).UnixMilli(), identity.NotAfter.UnixMilli())
	w, err := SignManifest(m, n.Credentials.Certificate.Certificate, n.Credentials.Signer, now)
	if err != nil {
		return err
	}
	if _, err = n.directory.Accept(w, now); err != nil {
		return err
	}
	// Local publication already owns its durable origin; no received-route
	// handoff authority is needed for this publisher itself.
	n.directory.CompleteRouteHandoff(*m.Route, now)
	if deadline, ok := n.directory.RecordDeadline(w, now); ok {
		m.AdmittedUntil = deadline
	}
	n.advertisement = m
	n.logAdmission(w, "local-publication", now)
	n.publicationDirty = false
	n.nextPublication = time.Now().Add(time.Second)
	for _, p := range n.peers {
		if p.sync != nil {
			p.sync.markAnnouncement(w, now)
			n.flushAnnouncements(p, now)
		}
	}
	n.refresh()
	return nil
}

func (n *Node) request(ctx context.Context, e nodeEvent) error {
	e.result = make(chan error, 1)
	select {
	case n.events <- e:
	case <-ctx.Done():
		return ctx.Err()
	case <-n.ctx.Done():
		return n.ctx.Err()
	}
	select {
	case err := <-e.result:
		return err
	case <-n.ctx.Done():
		return n.ctx.Err()
	}
}

// Attach owns the authenticated connection until return. No kernel interface is
// created until protocol negotiation succeeds. Outbound callers must use Credentials.PeerTLS; unknown-peer LAN listeners must
// derive the peer from their verified enrolled TLS chain. Admission rechecks that
// the certificate matches this complete device principal.
func (n *Node) Attach(ctx context.Context, peer meshid.Device, conn *quic.Conn) error {
	return n.AttachWithCost(ctx, peer, conn, 256)
}

// AttachWithCost adds an authenticated carrier link with its Babel metric.
// TCP uses 256, NAN 512, and slower carriers may supply a higher cost.
func (n *Node) AttachWithCost(ctx context.Context, peer meshid.Device, conn *quic.Conn, cost uint16) error {
	defer conn.CloseWithError(0, "wendy net link ended")
	certificateLifetime, err := n.verifyPeerCertificates(peer, conn.ConnectionState().TLS.PeerCertificates)
	if err != nil {
		return err
	}
	stream, maxIP, batches, err := openRouterControlFeatures(ctx, conn, n.Credentials.Device, peer, WholeIPDatagramLimit, true)
	if err != nil {
		return err
	}
	transport := carrierName(ctx, "quic")
	link := &quicNodeLink{conn: conn, stream: stream, sendIP: &carrierIPSender{sender: conn, negotiated: maxIP}, receiveIP: WholeIPDatagramLimit}
	if transport == "nan" {
		link.babelOut = make(chan []byte, 16)
	}
	return n.attachLink(WithCarrier(ctx, transport), peer, cost, certificateLifetime, link, batches)
}

// AttachStream admits a mutually authenticated TLS 1.3 byte stream. The
// carrier must verify the enrolled peer certificate before calling this method.
func (n *Node) AttachStream(ctx context.Context, peer meshid.Device, conn net.Conn, cost uint16) error {
	defer conn.Close()
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return errors.New("wendy net stream requires TLS")
	}
	certificateLifetime, err := n.verifyPeerCertificates(peer, tlsConn.ConnectionState().PeerCertificates)
	if err != nil {
		return err
	}
	boundPeer, batches, err := openStreamHelloFeatures(ctx, conn, n.Credentials.Device, peer, StreamALPN, true)
	if err != nil {
		return err
	}
	peer = boundPeer
	return n.attachLink(WithCarrier(ctx, carrierName(ctx, "tls-stream")), peer, cost, certificateLifetime, newStreamNodeLink(conn), batches)
}

// verifyPeerCertificates returns when the admitted link must end: the earlier
// verified path end of the peer's certificate and our own.
func (n *Node) verifyPeerCertificates(peer meshid.Device, certs []*x509.Certificate) (linkCertificateLifetime, error) {
	if len(certs) == 0 || len(certs) > 16 {
		return linkCertificateLifetime{}, errors.New("wendy net peer certificate missing")
	}
	chain := make([][]byte, len(certs))
	for i, cert := range certs {
		chain[i] = cert.Raw
	}
	now, certificateNow := n.certificateClocks()
	id, err := n.Credentials.VerifyTLS(chain, now)
	if err != nil {
		return linkCertificateLifetime{}, err
	}
	if id.Device.Principal() != peer.Principal() {
		return linkCertificateLifetime{}, errors.New("wendy net peer certificate does not match expected device")
	}
	own, err := n.Credentials.Verify(n.Credentials.Certificate.Certificate, time.Now())
	if err != nil {
		return linkCertificateLifetime{}, err
	}
	if n.cache != nil {
		// The authenticated handshake already supplied these exact bytes.
		// Retain them for descriptors rather than requesting the peer's leaf
		// and issuers again on the control channel.
		n.cache.rememberCertificates(chain, id.NotAfter, time.Now())
	}
	end := minTime(id.NotAfter, own.NotAfter)
	return linkCertificateLifetime{notAfter: end, deadline: now.Add(end.Sub(certificateNow)), chain: chain}, nil
}

// writeControls validates queued manifests again at the final node export
// boundary. Renewal or supersession while a previous write blocks must not
// send an obsolete signature or tear down a healthy neighbour link.
func (n *Node) writeControls(ctx context.Context, p *nodePeer) error {
	p.initControlWake()
	for {
		p.controlMu.Lock()
		select {
		case message := <-p.control:
			p.controlMu.Unlock()
			n.signalControlCredit(p)
			if err := n.writePeerControl(p, message); err != nil {
				return err
			}
			continue
		default:
			p.controlMu.Unlock()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.done:
			return io.ErrClosedPipe
		case <-p.controlReady:
		}
	}
}

func (p *nodePeer) initControlWake() {
	p.controlOnce.Do(func() { p.controlReady = make(chan struct{}, 1) })
}
func (p *nodePeer) wakeControl() {
	p.initControlWake()
	select {
	case p.controlReady <- struct{}{}:
	default:
	}
}

func (n *Node) attachLink(ctx context.Context, peer meshid.Device, cost uint16, certificateLifetime linkCertificateLifetime, link nodeLink, batches ...bool) error {
	defer link.Close()
	if cost == 0 || cost == ^uint16(0) {
		return errors.New("invalid wendy net link cost")
	}
	lease, _ := ctx.Value(connectionLeaseKey{}).(*ConnectionLease)
	p := &nodePeer{device: peer, cost: cost, transport: carrierName(ctx, "unknown"), link: link, control: make(chan ControlMessage, 128), done: make(chan struct{}), retire: make(chan struct{}), capacityLease: lease, certificateLifetime: certificateLifetime}
	p.haveBatches = len(batches) != 0 && batches[0]
	if !connectionReadyForCarrier(ctx, peer, cost, func() { _ = link.Close() }) {
		return nil
	}
	if err := n.request(ctx, nodeEvent{add: p}); err != nil {
		if errors.Is(err, ErrCarrierCapacityRetry) {
			markConnectionRetry(ctx)
		}
		return err
	}
	BindConnectionLink(ctx, p.id, p.cost, p.signalCapacityRetire)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		n.closePeerOnDone(ctx, cancel, p)
	}()
	done := make(chan error, 5)
	worker := func(f func() error) { wg.Add(1); go func() { defer wg.Done(); done <- f() }() }
	worker(func() error { return n.writeControls(ctx, p) })
	worker(func() error { return n.readControls(ctx, p) })
	worker(func() error { return n.readTUN(ctx, p) })
	worker(func() error { return n.readLink(ctx, p) })
	if carrier, ok := link.(*quicNodeLink); ok && carrier.babelOut != nil {
		worker(func() error { return carrier.writeBabel(ctx) })
	}
	err := <-done
	// Keep the TUN alive while Babel withdraws its routes. Closing its last
	// file descriptor first destroys the kernel link, making route deletion
	// fail with ENODEV and stopping the shared routing engine.
	removeErr := n.request(n.ctx, nodeEvent{id: p.id, remove: true})
	cancel()
	// Kernel.RemovePeer closes the TUN after route withdrawal. If node
	// cancellation interrupted the request, Node.Run's Kernel.Close owns it
	// instead: the event loop may still be finishing a FIB operation. Closing
	// the descriptor here would destroy its link before that operation ends.
	wg.Wait()
	if p.capacityRetire.Load() {
		markConnectionRetry(ctx)
		return errors.Join(ErrCarrierCapacityRetry, err, removeErr)
	}
	return errors.Join(err, removeErr)
}

// readTUN carries IPv6 payload along the selected mesh route.
func (n *Node) readTUN(ctx context.Context, p *nodePeer) error {
	buf := make([]byte, TunnelMTU+1)
	var sequence uint32
	for {
		size, err := p.tun.Read(buf)
		if err != nil {
			return err
		}
		packet := buf[:size]
		if !validIP(packet) {
			continue
		}
		n.gate.RLock()
		allowed := !n.stopped && tunCarries(n, p.id, packet)
		n.gate.RUnlock()
		if allowed {
			sequence++
			if talker, ok := p.link.(interface{ noteTalker([]byte, bool) }); ok {
				talker.noteTalker(packet, true)
			}
			if stream, ok := p.link.(interface{ SendIP(uint32, []byte) error }); ok {
				var err error
				if carrier, ok := stream.(*quicNodeLink); ok && p.transport == "nan" {
					err = carrier.sendIP.sendIPWithAdmission(sequence, packet, func(frame []byte) error {
						return carrier.sendIP.admitNANIP(ctx, func() bool {
							n.gate.RLock()
							defer n.gate.RUnlock()
							return ctx.Err() == nil && !n.stopped && tunCarries(n, p.id, packet)
						}, frame)
					})
				} else {
					err = stream.SendIP(sequence, packet)
				}
				if err != nil && !errors.Is(err, errCarrierRouteChanged) {
					_ = p.link.Close()
					return err
				}
			} else {
				fragments, _ := EncodeIP(sequence, packet)
				for _, d := range fragments {
					if err := p.link.SendDatagram(d); err != nil {
						_ = p.link.Close()
						return err
					}
				}
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

func (n *Node) readLink(ctx context.Context, p *nodePeer) error {
	assembler := &p.assembler
	if carrier, ok := p.link.(interface{ ipReceiveLimit() int }); ok {
		assembler.wholeIP = carrier.ipReceiveLimit() == WholeIPDatagramLimit
	}
	defer assembler.discard()
	for {
		d, err := assembler.receiveDatagram(ctx, p.link.ReceiveDatagram)
		if err != nil {
			return err
		}
		limit := DatagramLimit
		if len(d) > 0 && d[0] == PacketIP && assembler.wholeIP {
			limit = WholeIPDatagramLimit
		}
		if len(d) == 0 || len(d) > limit {
			return errors.New("invalid wendy net datagram")
		}
		switch d[0] {
		case PacketBabel:
			select {
			case n.events <- nodeEvent{id: p.id, packet: append([]byte(nil), d[1:]...)}:
			case <-ctx.Done():
				return ctx.Err()
			}
		case PacketIP:
			packet, err := assembler.Receive(d, time.Now())
			if err != nil {
				return err
			}
			if packet == nil {
				continue
			}
			switch packet[0] >> 4 {
			case 4, 6:
			default:
				continue
			}
			if stream, ok := p.link.(*streamNodeLink); ok && stream.diagIP && packet[0]>>4 == 6 && len(packet) >= 256 {
				id := binary.BigEndian.Uint32(d[1:5])
				if id%16 == 0 {
					log.Printf("wendy net BLE IP event=receive peer=%s packet_id=%d source=%s bytes=%d ts_unix_ns=%d", p.device.UUID(), id, net.IP(packet[8:24]), len(packet), time.Now().UnixNano())
				}
			}
			n.gate.RLock()
			if !n.stopped && linkAdmits(n, packet) {
				if talker, ok := p.link.(interface{ noteTalker([]byte, bool) }); ok {
					talker.noteTalker(packet, false)
				}
				_, err = p.tun.Write(packet)
			}
			n.gate.RUnlock()
			if err != nil {
				return err
			}
		default:
			// Datagram boundaries are retained by every carrier. Ignore optional
			// future kinds without disturbing an in-progress IP assembly.
			continue
		}
	}
}

func forwardLink(routes []babel.Route, dst netip.Addr) babel.LinkID {
	best := -1
	var link babel.LinkID
	for _, r := range routes {
		if r.Prefix.Contains(dst) && r.Prefix.Bits() > best {
			best = r.Prefix.Bits()
			link = r.Link
			if r.Local || r.Unreachable {
				link = 0
			}
		}
	}
	return link
}

// tunCarries admits IPv6 payload only along its selected Babel route. IPv4
// internet traffic travels inside the IPv6 sharing tunnel, never as raw mesh IP.
func tunCarries(n *Node, id babel.LinkID, packet []byte) bool {
	return len(packet) >= 40 && packet[0]>>4 == 6 && id != 0 &&
		forwardLink(n.forwardRoutes, netip.AddrFrom16([16]byte(packet[24:40]))) == id
}

// linkAdmits permits IPv6 from an admitted peer. Kernel routing and the sharing
// tunnel policy govern delivery; raw IPv4 is outside the mesh transport contract.
func linkAdmits(_ *Node, packet []byte) bool {
	return len(packet) >= 40 && packet[0]>>4 == 6
}

func (n *Node) Apply(routes []babel.Route) error {
	n.gate.Lock()
	n.paused = true
	if err := n.kernel.Apply(routes); err != nil {
		return err
	}
	var snapshot babel.Snapshot
	if n.routing != nil {
		snapshot = n.routing.Snapshot()
	}
	// Stage diagnostics under the forwarding barrier, but do not write logs
	// until persistence and Resume have succeeded and packet forwarding is unpaused.
	n.routeDiagnostics = nil
	reportRouteTransitions(n.forwardRoutes, routes, n.routeOrigins, n.routeInput, snapshot, time.Now(), func(event routeTransition) {
		n.routeDiagnostics = append(n.routeDiagnostics, event)
	})
	n.forwardRoutes = routes
	return nil
}

// advertiseLocalRoute is called only by the node-owned Babel engine. A durable
// checkpoint may advance inside the one-second manifest gate; only the latest
// successfully published proof permits its matching local route onto the wire.
func (n *Node) advertiseLocalRoute(id babel.RouterID, prefix netip.Prefix, seqno uint16) bool {
	proof := n.advertisement.Route
	return proof != nil && proof.RouterID == id && proof.Prefix == prefix && proof.Seqno == seqno &&
		!n.advertisement.Withdraw && n.advertisement.LeaseDeadline().After(time.Now())
}

func (n *Node) Persist(cp babel.Checkpoint) error {
	next := n.state
	next.Babel = &cp
	if err := n.store.Save(next); err != nil {
		return err
	}
	n.state = next
	// A sequence request can advance our origin during any routing event.
	// Sign only after its checkpoint is durable. Babel retains a bounded trigger
	// while the one-second gate coalesces changes, then exports the current local
	// sequence promptly after its matching signed proof has been queued.
	if n.advertisement.Route == nil || n.advertisement.Route.Seqno != cp.Seqno {
		return n.publish()
	}
	return nil
}
func (n *Node) Resume() error {
	diagnostics := n.routeDiagnostics
	n.routeDiagnostics = nil
	if n.paused {
		n.paused = false
		n.gate.Unlock()
	}
	for _, event := range diagnostics {
		logRouteTransition(event)
	}
	return nil
}
func (n *Node) Stop() error {
	if !n.paused {
		n.gate.Lock()
	}
	n.stopped = true
	n.routeDiagnostics = nil
	err := n.kernel.Stop()
	n.paused = false
	n.gate.Unlock()
	return err
}
func (n *Node) Send(d babel.Datagram) error {
	p := n.peers[d.Link]
	if p == nil {
		return fmt.Errorf("missing link %d", d.Link)
	}
	if err := p.link.SendDatagram(append([]byte{PacketBabel}, d.Payload...)); err != nil {
		_ = p.link.Close()
		// A failed carrier must withdraw its link, not stop the shared node.
		return nil
	}
	return nil
}

// Recheck the actual carrier certificate, not a newer leaf for the same
// principal learned through gossip. Only positive revocation evidence closes
// an established carrier: an expired or unreachable CRL must not take a site's
// mesh down, and the node never judges its own identity here. Closing and
// removing the link withdraws routes and tears down its forwarding interface
// through the normal owner.
func (n *Node) revalidatePeerCertificates(now time.Time) error {
	for id, p := range n.peers {
		if len(p.certificateLifetime.chain) == 0 {
			continue
		}
		_, err := n.Credentials.VerifyTLS(p.certificateLifetime.chain, now)
		if !errors.Is(err, revocation.ErrRevoked) {
			continue
		}
		n.closePeer(p, "certificate-revoked", err)
		if err := n.handle(nodeEvent{id: id, remove: true}); err != nil {
			return err
		}
	}
	return nil
}
