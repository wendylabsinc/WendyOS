package ros2camera

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/agent/camera"
	"github.com/wendylabsinc/wendy/go/internal/rtps"
)

const (
	reconcileInterval = time.Minute
	firstFrameTimeout = 15 * time.Second
	containerWait     = 2 * time.Second
	minFrameInterval  = 30 * time.Millisecond
	mediumRawInterval = 60 * time.Millisecond
	largeRawInterval  = 100 * time.Millisecond
	maxTopicLength    = 255
	mediumRawBytes    = 2 * 1024 * 1024
	largeRawBytes     = 4 * 1024 * 1024
)

// Loopback is the shared v4l2loopback control surface owned by ipcam.Loopback.
type Loopback interface {
	EnsureNode(ctx context.Context, id uint32, label string) error
	NodePath(id uint32) (string, bool)
}

// Graph identifies an app-local ROS 2 graph. Participants are created inside
// NetworkNamespacePID for both loopback-only and externally reachable ROS 2
// discovery, without exposing either graph to the host namespace.
type Graph struct {
	Key                 string
	InstanceKey         string
	DomainID            int
	NetworkNamespacePID uint32
	HostNetwork         bool
	// RetainOnly identifies an unreadable container by InstanceKey alone.
	// Its existing participants can stay, but no network may be joined.
	RetainOnly bool
	// SensorRead reports that the app holds the sensor-read entitlement, which
	// is what allows it to read the generic channels of paired sensor sources.
	SensorRead bool
	// Verify confirms that InstanceKey still owns NetworkNamespacePID after a
	// stable namespace handle is captured but before it is entered, and once
	// more before discovery starts.
	Verify func(context.Context) bool
}

type GraphSource func(context.Context) ([]Graph, error)

type cameraWriter interface {
	WriteFrame(frame Frame) error
	Close() error
}

type Camera struct {
	ID        uint32
	StableID  string
	Graph     string
	Name      string
	Topic     string
	Type      string
	DomainID  int
	Interface string
	Path      string
}

type discoveryLease interface {
	Endpoints() []rtps.Endpoint
	Changed() <-chan struct{}
	Samples() <-chan rtps.Sample
	Done() <-chan struct{}
	Interface() string
	Subscribe(rtps.Endpoint) error
	Unsubscribe(rtps.GUID)
	Close() error
}

type writerKey struct {
	lease discoveryLease
	guid  rtps.GUID
}

type participantState struct {
	endpointMu  sync.Mutex
	participant discoveryLease
	stopped     bool
	cancel      context.CancelFunc
	iface       string
	domainID    int
	netnsPID    uint32
	graphKey    string
}

type cameraState struct {
	Camera
	pumpMu        sync.Mutex
	endpoint      rtps.Endpoint
	participant   discoveryLease
	subscribed    bool
	ready         chan struct{}
	readyClosed   bool
	selectedReady bool // the selected publisher itself has delivered a picture
	writer        cameraWriter
	loggedError   bool
	active        bool
	viewRefs      int
	preparing     int // subset of viewRefs held through container startup
	lastFrame     time.Time
	lastSuccess   time.Time
	grace         time.Duration
	recovery      *writerRecovery
	check         validationSlot
	selectedH264  *h264Probe
}

// Manager owns DDS discovery and the frame pumps feeding ROS 2 loopback nodes.
type Manager struct {
	ctx           context.Context
	cancel        context.CancelFunc
	logger        *zap.Logger
	loopback      Loopback
	graphs        GraphSource
	registry      *registry
	newWriter     func(string) cameraWriter
	h264Decoder   func() h264Decoder
	noH264Warning sync.Once

	refresh         chan struct{}
	reconcileMu     sync.Mutex
	pool            *rtps.Pool
	ownPool         bool
	hostInterfaces  func() ([]string, error)
	graphInterfaces func(rtps.Config) ([]string, error)
	acquire         func(context.Context, rtps.Config) (discoveryLease, error)
	mu              sync.Mutex
	participants    map[string]*participantState
	cameras         map[uint32]*cameraState
	byKey           map[string]*cameraState
	byWriter        map[writerKey]*cameraState
	containerUse    bool
	probeSlot       chan struct{}
	probeBytes      int
	queuedPreviews  map[validationSlot]*validation
	started         bool
	wg              sync.WaitGroup

	// graphParticipants maps each container to its participant keys under
	// reconcileMu. Several host-network apps can share a participant.
	graphParticipants map[string][]string
}

func NewManager(ctx context.Context, logger *zap.Logger, loopback Loopback, registryPath string, graphs GraphSource, pool *rtps.Pool) *Manager {
	ctx, cancel := context.WithCancel(ctx)
	r := newRegistry(registryPath)
	if err := r.load(); err != nil {
		logger.Warn("loading ROS 2 camera registry failed", zap.Error(err))
	}
	ownPool := pool == nil
	if ownPool {
		pool = rtps.NewPool()
	}
	return &Manager{
		ctx: ctx, cancel: cancel, logger: logger, loopback: loopback, graphs: graphs,
		refresh:  make(chan struct{}, 1),
		registry: r, newWriter: newFrameWriter, pool: pool, ownPool: ownPool,
		hostInterfaces: rtps.HostInterfaces, graphInterfaces: rtps.DiscoveryInterfaces,
		acquire:      func(ctx context.Context, cfg rtps.Config) (discoveryLease, error) { return pool.Acquire(ctx, cfg) },
		participants: map[string]*participantState{}, cameras: map[uint32]*cameraState{},
		byKey: map[string]*cameraState{}, byWriter: map[writerKey]*cameraState{},
		h264Decoder: systemH264Decoder, probeSlot: make(chan struct{}, 1),
	}
}

func (m *Manager) Start() {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()
	if m.ctx.Err() != nil {
		return
	}
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return
	}
	m.started = true
	m.mu.Unlock()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.reconcile(m.ctx)
		ticker := time.NewTicker(reconcileInterval)
		defer ticker.Stop()
		for {
			select {
			case <-m.ctx.Done():
				return
			case <-ticker.C:
			case <-m.refresh:
			}
			m.reconcile(m.ctx)
		}
	}()
}

// RequestRefresh queues a graph scan without blocking app startup. A burst
// of starts during a scan needs only one more pass over the running graphs.
func (m *Manager) RequestRefresh() {
	select {
	case m.refresh <- struct{}{}:
	default:
	}
}

func (m *Manager) Refresh(ctx context.Context) { m.reconcile(ctx) }

func (m *Manager) reconcile(ctx context.Context) {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()
	if m.ctx.Err() != nil || ctx.Err() != nil {
		return
	}
	desired := map[string]bool{}
	// Domain zero on physical wired interfaces covers robot-native graphs,
	// including the Go2's /frontvideostream publisher.
	// SECURITY: Domain 0 on these interfaces is intentionally a trusted robot-LAN
	// boundary because standard ROS 2 discovery has no source authentication.
	// The operator-facing docs require untrusted peers to be segmented away.
	ifaces, ifaceErr := m.hostInterfaces()
	for _, iface := range ifaces {
		desired[participantKey(iface, 0, 0, "host")] = true
		m.ensureParticipant(iface, 0, 0, "host:"+iface, "host", nil)
	}
	complete := ifaceErr == nil
	if m.graphs != nil {
		if found, err := m.graphs(ctx); err == nil {
			coverage := make(map[string][]string, len(found))
			for _, graph := range found {
				if graph.RetainOnly {
					// Carry forward only this container's existing coverage.
					// Never enter a namespace or start a reader on a failed read.
					if keys := m.graphParticipants[graph.InstanceKey]; len(keys) != 0 {
						coverage[graph.InstanceKey] = keys
						for _, key := range keys {
							desired[key] = true
						}
					}
					continue
				}
				if graph.DomainID >= 0 && graph.DomainID <= 232 && graph.NetworkNamespacePID != 0 {
					want := func(key string) {
						desired[key] = true
						coverage[graph.InstanceKey] = append(coverage[graph.InstanceKey], key)
					}
					if graph.HostNetwork {
						// Reuse host camera identities across app restarts.
						for _, iface := range append([]string{"lo"}, ifaces...) {
							m.ensureParticipant(iface, graph.DomainID, 0, "host:"+iface, "host", nil)
							if ifaceErr == nil {
								want(participantKey(iface, graph.DomainID, 0, "host"))
							}
						}
						if ifaceErr != nil {
							// The partial list can omit a working wired reader.
							m.retainGraph(want, graph)
						}
						continue
					}
					var verify func() bool
					if graph.Verify != nil {
						verify = func() bool { return graph.Verify(ctx) }
					}
					ifaces, err := m.graphInterfaces(rtps.Config{NetworkNamespacePID: graph.NetworkNamespacePID, VerifyNetworkNamespace: verify})
					if err != nil {
						// Keep what this graph already has, but let every other
						// stale participant go: one container whose namespace
						// cannot be entered must not pin the rest until restart.
						m.retainGraph(want, graph)
						m.logger.Debug("enumerating ROS 2 camera interfaces failed", zap.String("instance", graph.InstanceKey), zap.Uint32("network_namespace_pid", graph.NetworkNamespacePID), zap.Error(err))
						continue
					}
					for _, iface := range ifaces {
						want(participantKey(iface, graph.DomainID, graph.NetworkNamespacePID, graph.InstanceKey))
						m.ensureParticipant(iface, graph.DomainID, graph.NetworkNamespacePID, graph.Key, graph.InstanceKey, graph.Verify)
					}
				}
			}
			m.graphParticipants = coverage
		} else {
			complete = false
			m.logger.Debug("listing ROS 2 camera graphs failed", zap.Error(err))
		}
	}
	if complete {
		m.stopStaleParticipants(desired)
	}
}

// retainGraph marks the participants already serving graph as desired.
func (m *Manager) retainGraph(want func(string), graph Graph) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, state := range m.participants {
		if graph.HostNetwork {
			if state.netnsPID == 0 && state.domainID == graph.DomainID {
				want(key)
			}
		} else if state.graphKey == graph.Key && state.netnsPID == graph.NetworkNamespacePID && state.domainID == graph.DomainID {
			want(key)
		}
	}
}

func participantKey(iface string, domain int, netnsPID uint32, instanceKey string) string {
	return fmt.Sprintf("%s:%d:%s:%d", instanceKey, netnsPID, iface, domain)
}

func (m *Manager) ensureParticipant(iface string, domain int, netnsPID uint32, graphKey, instanceKey string, verify func(context.Context) bool) {
	key := participantKey(iface, domain, netnsPID, instanceKey)
	m.mu.Lock()
	if _, ok := m.participants[key]; ok {
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()
	var verifyNamespace func() bool
	if verify != nil {
		verifyNamespace = func() bool { return verify(m.ctx) }
	}
	participantCtx, cancel := context.WithCancel(m.ctx)
	p, err := m.acquire(participantCtx, rtps.Config{
		DomainID: domain, Interface: iface, NetworkNamespacePID: netnsPID,
		VerifyNetworkNamespace: verifyNamespace,
	})
	if err != nil {
		cancel()
		m.logger.Debug("starting ROS 2 camera discovery failed", zap.String("interface", iface), zap.Int("domain_id", domain), zap.Uint32("network_namespace_pid", netnsPID), zap.Error(err))
		return
	}
	if verify != nil && !verify(m.ctx) {
		cancel()
		p.Close() //nolint:errcheck
		m.logger.Debug("discarding ROS 2 camera namespace after container changed", zap.String("instance", instanceKey), zap.Uint32("network_namespace_pid", netnsPID))
		return
	}
	state := &participantState{participant: p, cancel: cancel, iface: p.Interface(), domainID: domain, netnsPID: netnsPID, graphKey: graphKey}
	m.mu.Lock()
	if _, raced := m.participants[key]; raced {
		m.mu.Unlock()
		cancel()
		p.Close() //nolint:errcheck
		return
	}
	m.participants[key] = state
	m.mu.Unlock()

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer p.Close()
		for {
			select {
			case <-participantCtx.Done():
				return
			case <-p.Done():
				return
			case <-p.Changed():
				m.syncEndpoints(state)
			case sample := <-p.Samples():
				m.handleSample(p, sample)
			}
		}
	}()
}

func (m *Manager) stopStaleParticipants(desired map[string]bool) {
	m.mu.Lock()
	var stale []*participantState
	type staleCamera struct {
		camera      *cameraState
		participant discoveryLease
	}
	var staleCameras []staleCamera
	for key, participant := range m.participants {
		if desired[key] {
			continue
		}
		delete(m.participants, key)
		participant.stopped = true
		stale = append(stale, participant)
		for _, cam := range m.cameras {
			if cam.participant == participant.participant {
				m.retireCameraLocked(cam)
				staleCameras = append(staleCameras, staleCamera{camera: cam, participant: participant.participant})
			}
		}
	}
	m.mu.Unlock()
	for _, participant := range stale {
		participant.cancel()
		_ = participant.participant.Close()
	}
	for _, item := range staleCameras {
		item.camera.pumpMu.Lock()
		m.mu.Lock()
		if !item.camera.active && item.camera.participant == item.participant {
			m.closeWriterLocked(item.camera)
		}
		m.mu.Unlock()
		item.camera.pumpMu.Unlock()
	}
	// A replacement lease may have replayed discovery while the old lease was
	// still selected. Replay survivors after retirement so a restart or one
	// container disappearing cannot leave a shared graph's camera inactive.
	if len(stale) != 0 {
		m.mu.Lock()
		remaining := make([]*participantState, 0, len(m.participants))
		for _, state := range m.participants {
			remaining = append(remaining, state)
		}
		m.mu.Unlock()
		for _, state := range remaining {
			m.syncEndpoints(state)
		}
	}
}

// Read the complete snapshot on each coalesced notification. Removals deactivate
// cameras and release subscriptions; late consumers see already discovered writers.
func (m *Manager) syncEndpoints(p *participantState) {
	// Cleanup replay and discovery notifications must read and apply snapshots
	// in order, or an older snapshot can remove a newly discovered camera.
	p.endpointMu.Lock()
	defer p.endpointMu.Unlock()

	endpoints := p.participant.Endpoints()
	type wireTopic struct{ topic, typeName string }
	present := make(map[rtps.GUID]wireTopic, len(endpoints))
	writers := make(map[wireTopic][]rtps.GUID)
	for _, ep := range endpoints {
		key := wireTopic{ep.Topic, ep.Type}
		present[ep.GUID] = key
		if SupportsType(ep.Type) {
			writers[key] = append(writers[key], ep.GUID)
		}
	}
	m.mu.Lock()
	var removed []*cameraState
	for _, cam := range m.cameras {
		if cam.participant != p.participant || !cam.active {
			continue
		}
		topic := wireTopic{cam.endpoint.Topic, cam.endpoint.Type}
		// A coalesced disposal and announcement can reuse a GUID for a
		// different topic. Release the old subscription before registering it.
		if r := cam.recovery; r != nil {
			for _, trial := range append([]*publisherTrial{r.candidate, r.overlap}, r.previews...) {
				if trial != nil && present[trial.GUID] != topic {
					m.unsubscribeTrialLocked(cam, trial)
					if !trial.preview && r.candidate == nil {
						m.stopRotationLocked(cam)
					}
				}
			}
		}
		if present[cam.endpoint.GUID] != topic {
			m.retireCameraLocked(cam)
			removed = append(removed, cam)
		} else {
			// Update the timer's choices before releasing the lock. Registering
			// another camera below can block while its node is created.
			m.syncRecoveryLocked(cam, writers[topic])
		}
	}
	m.mu.Unlock()
	for _, cam := range removed {
		cam.pumpMu.Lock()
		m.mu.Lock()
		if !cam.active {
			m.closeWriterLocked(cam)
		}
		m.mu.Unlock()
		cam.pumpMu.Unlock()
	}
	for _, ep := range endpoints {
		m.registerEndpoint(p, ep)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, cam := range m.cameras {
		if cam.active && cam.participant == p.participant && cam.recovery == nil {
			m.syncRecoveryLocked(cam, writers[wireTopic{cam.endpoint.Topic, cam.endpoint.Type}])
		}
	}
}

func (m *Manager) retireCameraLocked(cam *cameraState) {
	m.unsubscribeLocked(cam)
	delete(m.byWriter, writerKey{cam.participant, cam.endpoint.GUID})
	cam.active = false
	cam.recovery = nil
}

func (m *Manager) unsubscribeLocked(cam *cameraState) {
	m.stopProbeLocked(cam)
	if cam.subscribed && cam.participant != nil {
		cam.participant.Unsubscribe(cam.endpoint.GUID)
	}
	cam.subscribed = false
	cam.check.cancel()
	if cam.selectedH264 != nil {
		// Reopening this publisher still needs split packet assembly.
		// Never carry encoder settings across subscriptions.
		cam.selectedH264 = &h264Probe{original: cam.selectedH264.original}
		cam.lastFrame = time.Time{}
	}
}

func (m *Manager) closeWriterLocked(cam *cameraState) {
	if cam.writer != nil {
		_ = cam.writer.Close()
		cam.writer = nil
	}
	// Pending Acquire calls for this camera still wait on the open channel
	// across publisher changes. Only a previously ready writer needs a reset.
	if cam.readyClosed {
		cam.ready = make(chan struct{})
		cam.readyClosed = false
	}
}

func (m *Manager) registerEndpoint(p *participantState, endpoint rtps.Endpoint) {
	if !SupportsType(endpoint.Type) {
		return
	}
	topic := TopicName(endpoint.Topic)
	if !validTopicName(topic) {
		m.logger.Debug("ignoring ROS 2 camera with invalid topic name")
		return
	}
	// Namespace identity prevents two isolated apps that happen to use the same
	// domain and topic name from collapsing into one camera.
	key := fmt.Sprintf("graph=%s;domain=%d;topic=%s", p.graphKey, p.domainID, topic)
	id, err := m.registry.idFor(key)
	if err != nil {
		m.logger.Warn("allocating ROS 2 camera ID failed", zap.String("topic", topic), zap.Error(err))
		return
	}

	m.mu.Lock()
	if p.stopped || m.ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	cam := m.byKey[key]
	if cam == nil {
		name := "ROS 2 " + topic
		if endpoint.Type == TypeGo2FrontVideo || endpoint.Type == "unitree_go/msg/Go2FrontVideoData" {
			name = "Unitree Go2 front camera"
		}
		cam = &cameraState{Camera: Camera{ID: id, StableID: "ros2:" + base64.RawURLEncoding.EncodeToString([]byte(key)), Graph: p.graphKey, Name: name, Topic: topic, Type: endpoint.Type, DomainID: p.domainID, Interface: p.iface}, ready: make(chan struct{})}
		m.byKey[key], m.cameras[id] = cam, cam
	}
	// Discovery order must never displace a selected writer. Check under
	// the same lock as any promotion from a successful frame.
	if cam.active && cam.participant != nil && (cam.participant != p.participant || cam.endpoint.GUID != endpoint.GUID) {
		m.mu.Unlock()
		return
	}
	if cam.active && cam.participant == p.participant && cam.endpoint.GUID == endpoint.GUID {
		wanted := m.containerUse || cam.viewRefs > 0
		m.mu.Unlock()
		if wanted {
			_ = m.ensureSubscribed(cam)
		}
		return
	}
	if cam.active {
		delete(m.byWriter, writerKey{cam.participant, cam.endpoint.GUID})
	}
	m.unsubscribeLocked(cam)
	cam.recovery = nil
	cam.selectedH264 = nil
	cam.lastFrame = time.Time{}
	cam.endpoint, cam.participant = endpoint, p.participant
	cam.Type, cam.Interface = endpoint.Type, p.iface
	cam.active = true
	cam.subscribed = false
	m.byWriter[writerKey{p.participant, endpoint.GUID}] = cam
	wanted := m.containerUse || cam.viewRefs > 0
	m.mu.Unlock()

	if m.loopback != nil {
		if err := m.loopback.EnsureNode(m.ctx, id, nameForNode(cam.Name, id)); err != nil {
			m.logger.Debug("creating ROS 2 camera loopback failed", zap.Uint32("camera_id", id), zap.Error(err))
		}
	}
	if wanted {
		m.ensureSubscribed(cam)
	}
}

func nameForNode(name string, id uint32) string {
	const max = 31
	label := fmt.Sprintf("Wendy ROS2 camera %d", id)
	if len(name) <= max {
		label = name
	}
	return label
}

func validTopicName(topic string) bool {
	if len(topic) < 2 || len(topic) > maxTopicLength || topic[0] != '/' {
		return false
	}
	for i := 1; i < len(topic); i++ {
		c := topic[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '/' {
			continue
		}
		return false
	}
	return true
}

func (m *Manager) ensureSubscribed(cam *cameraState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ensureSubscribedLocked(cam)
}

func (m *Manager) ensureSubscribedLocked(cam *cameraState) error {
	if cam.subscribed || (!m.containerUse && cam.viewRefs == 0) {
		return nil
	}
	if cam.participant == nil || !cam.active {
		return errors.New("ROS 2 camera publisher is unavailable")
	}
	if err := cam.participant.Subscribe(cam.endpoint); err != nil {
		return err
	}
	cam.subscribed = true
	if isGo2Video(cam.Type) && cam.selectedH264 == nil {
		// The initial publisher uses the same split-packet assembly as a
		// replacement, without requiring a native decoder for pass-through.
		cam.selectedH264 = &h264Probe{original: true}
	}
	cam.selectedReady = false
	cam.lastSuccess = time.Now()
	cam.grace = writerSilence
	m.watchWriterLocked(cam)
	return nil
}

func (m *Manager) handleSample(p discoveryLease, sample rtps.Sample) {
	key := writerKey{p, sample.Writer}
	m.mu.Lock()
	cam := m.byWriter[key]
	wanted := cam != nil && cam.active && (cam.viewRefs > 0 || m.containerUse)
	typeName := ""
	if cam != nil {
		typeName = cam.Type
	}
	m.mu.Unlock()
	if !wanted {
		return
	}
	if m.loopback == nil {
		return
	}
	cam.pumpMu.Lock()
	defer cam.pumpMu.Unlock()
	path, ok := m.loopback.NodePath(cam.ID)
	if !ok {
		return
	}
	now := time.Now()
	m.mu.Lock()
	if !cam.active || cam.participant != p || m.byWriter[key] != cam || (cam.viewRefs == 0 && !m.containerUse) {
		m.mu.Unlock()
		return
	}
	// The trial writer has its own rate limit. A malformed backup must
	// never delay a picture from the returning original.
	var probe *publisherTrial
	lastFrame, h264 := &cam.lastFrame, cam.selectedH264
	if cam.endpoint.GUID != sample.Writer {
		probe = cam.recovery.trial(sample.Writer)
		if probe == nil {
			m.mu.Unlock()
			return
		}
		lastFrame = &probe.lastFrame
		if isGo2Video(typeName) {
			h264 = &probe.h264
		}
	}
	interval := frameInterval(typeName, len(sample.Payload), probe != nil)
	charge := now
	limited := now.Sub(*lastFrame) < interval
	checkAfterPreview := probe != nil && !probe.preview && probe.previewCheck != nil && probe.check == nil
	if limited && h264 != nil && h264.inSync && !now.Before(*lastFrame) {
		// A late reference picture can arrive just before every IDR.
		// Allow one early picture and charge it to the next slot so
		// small delivery jitter does not break the entire stream.
		charge = lastFrame.Add(interval)
		limited = false
	}
	// An older fragmented keyframe may finish after a speculative
	// picture. Only a confirmed picture can make it obsolete.
	fallback := checkAfterPreview && h264 != nil && h264.pending != nil &&
		sample.SN > 0 && sample.SN < h264.pending.firstSN && sample.SN > h264.lastSN
	if h264 != nil && !fallback && !h264.acceptSequence(sample.SN) {
		m.mu.Unlock()
		// An older picture must never play backwards, but it can be the
		// only definition of a parameter ID used by a later keyframe.
		if frame, ok, err := decodeGo2H264Frame(sample.Payload); ok && err == nil {
			_, _ = h264.accessUnit(frame.Data, sample.SN, true)
		}
		return
	}
	if limited && (h264 == nil || (h264.pending == nil && len(sample.Payload) > camera.H264ParameterSetCacheBytes)) {
		if h264 != nil {
			h264.inSync = false
		}
		m.mu.Unlock()
		return
	}
	if h264 == nil {
		*lastFrame = now
	}
	m.mu.Unlock()

	frame, err := DecodeFrame(typeName, sample.Payload)
	if fallback && (err != nil || frame.Codec != CodecH264) {
		return
	}
	if err == nil && h264 != nil && frame.Codec == CodecH264 {
		frame.Data, err = h264.accessUnit(frame.Data, sample.SN, false)
		if fallback && (err != nil || !isKeyframe(frame)) {
			return
		}
		if err == nil && len(frame.Data) == 0 {
			if probe != nil {
				probe.waitingForKeyframe = true
			}
			return
		}
	}
	if h264 != nil {
		// An independent scheduled keyframe needs its own validation
		// even if an earlier keyframe is still waiting for the decoder.
		if h264.pending != nil && !(checkAfterPreview && err == nil && isKeyframe(frame)) {
			m.holdReference(h264.pending, frame, err, now, max(cap(sample.Payload), cap(frame.Data)))
			return
		}
		if limited || err != nil {
			// Later pictures can depend on the missing data.
			h264.inSync = false
		}
		if limited {
			return
		}
		m.mu.Lock()
		*lastFrame = charge
		m.mu.Unlock()
	}
	if err != nil {
		if probe != nil {
			m.rejectProbeFrame(cam, key, probe, err)
		} else {
			m.logCameraErrorOnce(cam, "decoding ROS 2 camera frame failed", err)
		}
		return
	}
	restarting := frame.Codec == CodecH264 && h264 != nil && !h264.original && !h264.inSync
	if restarting || (probe != nil && frame.Codec != CodecH264 && !isRawImageType(typeName)) {
		if frame.Codec != CodecH264 {
			// Rule out incomplete scans before attempting the expensive check.
			if _, whole := camera.JPEGFrameInBuffer(frame.Data); !whole {
				m.rejectProbeFrame(cam, key, probe, errors.New("incomplete MJPEG scan"))
				return
			}
		}
		m.checkReplacement(cam, key, probe, path, frame, now, max(cap(sample.Payload), cap(frame.Data)), sample.SN)
		return
	}
	m.writeFrame(cam, key, probe, path, frame, now, false)
}

// Caller holds pumpMu. A trial can finish after the old camera resumed,
// the viewer left or the same GUID was selected for a different attempt.
func (m *Manager) writeFrame(cam *cameraState, key writerKey, probe *publisherTrial, path string, frame Frame, now time.Time, latePreview bool) {
	m.mu.Lock()
	candidate := probe != nil
	if m.ctx.Err() != nil || !cam.active || m.byWriter[key] != cam || (cam.viewRefs == 0 && !m.containerUse) ||
		(candidate && cam.recovery.trial(key.guid) != probe) {
		m.mu.Unlock()
		return
	}
	if cam.writer == nil {
		cam.writer = m.newWriter(path)
	}
	w := cam.writer
	selected := cam.selectedH264
	m.mu.Unlock()
	if err := w.WriteFrame(frame); err != nil {
		// A refused early format belongs to the same turn as its
		// validation, even when the write completes after selection.
		if latePreview {
			return
		}
		if !candidate && selected != nil {
			selected.inSync = false
		}
		if candidate {
			m.rejectProbeFrame(cam, key, probe, err)
		} else {
			m.logCameraErrorOnce(cam, "writing ROS 2 camera loopback failed", err)
		}
		return
	}
	if !candidate && frame.Codec == CodecH264 && !h264HasPicture(frame.Data) {
		// Pass the active encoder's settings through without treating
		// them as a picture or renewing its silence deadline.
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Discovery can replace a trial while WriteFrame is blocked. A
	// returning publisher can reuse the same key with a different reader.
	if !cam.active || m.byWriter[key] != cam || (candidate && cam.recovery.trial(key.guid) != probe) {
		return
	}
	// During the selected writer's initial grace a startup picture
	// can open the loopback, but must not take over a viewer's stream.
	// Keep serving this preview until the original returns or the
	// unchanged recovery timer gives a backup its scheduled turn.
	if candidate && probe.preview && cam.recovery.attempts == 0 && (cam.viewRefs > cam.preparing || m.containerUse) {
		if frame.Codec == CodecH264 {
			probe.h264.inSync = true
		}
		if !cam.readyClosed {
			close(cam.ready)
			cam.readyClosed = true
			cam.recovery.detach(probe)
			m.stopPreviewsLocked(cam, 0)
			cam.recovery.previews = append(cam.recovery.previews, probe)
		}
		return
	}
	m.acceptWriterLocked(cam, probe, now, frame.Codec == CodecH264)
}

func (m *Manager) acceptWriterLocked(cam *cameraState, probe *publisherTrial, now time.Time, h264 bool) {
	candidate := probe != nil
	success := time.Now()
	cam.grace = cam.nextGrace(success, candidate)
	cam.selectedReady = true
	if candidate {
		// Promote only after a usable frame reached the existing loopback.
		// Keep the camera identity, writer and pending readiness signal.
		delete(m.byWriter, writerKey{cam.participant, cam.endpoint.GUID})
		cam.participant.Unsubscribe(cam.endpoint.GUID)
		cam.endpoint = probe.Endpoint
		cam.selectedH264 = nil
		cam.check.cancel()
		if h264 {
			cam.selectedH264 = &probe.h264
			// A good preview can promote the writer before its scheduled
			// keyframe is validated. Keep that check and its references
			// with the same stream so playback can continue.
			// Only a newer pending chain follows the winning picture.
			// Any older fallback is canceled with the remaining checks.
			if probe.h264.pending != nil {
				cam.check, probe.check = probe.check, nil
			}
		}
		probe.previewCheck.cancel()
		probe.check.cancel()
		cam.recovery.detach(probe)
		cam.lastFrame = now
	}
	if cam.selectedH264 != nil && h264 {
		cam.selectedH264.inSync = true
	}
	cam.lastSuccess = success
	m.watchWriterLocked(cam)
	if !cam.readyClosed {
		close(cam.ready)
		cam.readyClosed = true
	}
}

func isRawImageType(typeName string) bool {
	return typeName == TypeImage || typeName == "sensor_msgs/msg/Image"
}

func frameInterval(typeName string, payloadBytes int, candidate bool) time.Duration {
	if !candidate && !isRawImageType(typeName) {
		return minFrameInterval
	}
	// Limit work on the shared lease by sample size for both raw encoding
	// and candidate scan checks. Established compressed feeds pass through.
	if payloadBytes > largeRawBytes {
		return largeRawInterval
	}
	if payloadBytes > mediumRawBytes {
		return mediumRawInterval
	}
	return minFrameInterval
}

func (m *Manager) logCameraErrorOnce(cam *cameraState, message string, err error) {
	m.mu.Lock()
	if cam.loggedError {
		m.mu.Unlock()
		return
	}
	cam.loggedError = true
	m.mu.Unlock()
	m.logger.Warn(message, zap.Uint32("camera_id", cam.ID), zap.String("topic", cam.Topic), zap.Error(err))
}

func (m *Manager) List() []Camera {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Camera, 0, len(m.cameras))
	for _, state := range m.cameras {
		if !state.active {
			continue
		}
		cam := state.Camera
		if m.loopback != nil {
			cam.Path, _ = m.loopback.NodePath(cam.ID)
		}
		out = append(out, cam)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (m *Manager) Get(id uint32) (Camera, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.getLocked(id)
}

func (m *Manager) getLocked(id uint32) (Camera, bool) {
	state := m.cameras[id]
	if state == nil || !state.active {
		return Camera{}, false
	}
	cam := state.Camera
	if m.loopback != nil {
		cam.Path, _ = m.loopback.NodePath(id)
	}
	return cam, true
}

// Acquire starts the DDS subscription and waits until the loopback writer has
// configured the node with its first frame. Waiting avoids opening an
// exclusive-caps v4l2loopback node while it still advertises OUTPUT-only.
func (m *Manager) Acquire(ctx context.Context, id uint32) (Camera, func(), error) {
	m.mu.Lock()
	cam := m.cameras[id]
	if cam != nil && cam.active {
		cam.viewRefs++
	} else {
		cam = nil
	}
	m.mu.Unlock()
	if cam == nil {
		return Camera{}, nil, fmt.Errorf("ROS 2 camera %d not found", id)
	}
	if m.loopback == nil {
		m.release(cam)
		return Camera{}, nil, errors.New("ROS 2 loopback camera support unavailable")
	}
	if err := m.loopback.EnsureNode(ctx, id, nameForNode(cam.Name, id)); err != nil {
		m.release(cam)
		return Camera{}, nil, err
	}
	if err := m.ensureSubscribed(cam); err != nil {
		m.release(cam)
		return Camera{}, nil, err
	}
	timer := time.NewTimer(firstFrameTimeout)
	defer timer.Stop()
	for {
		// A writer can be replaced again between waking up and taking the
		// lock. Check readiness and snapshot the camera together.
		m.mu.Lock()
		if cam.readyClosed {
			result, ok := m.getLocked(id)
			m.mu.Unlock()
			if !ok {
				m.release(cam)
				return Camera{}, nil, errors.New("ROS 2 camera publisher stopped before streaming began")
			}
			var once sync.Once
			return result, func() { once.Do(func() { m.release(cam) }) }, nil
		}
		ready := cam.ready
		m.mu.Unlock()
		select {
		case <-ready:
		case <-ctx.Done():
			m.release(cam)
			return Camera{}, nil, ctx.Err()
		case <-timer.C:
			m.release(cam)
			return Camera{}, nil, fmt.Errorf("timed out waiting for the first frame on %s", cam.Topic)
		}
	}
}

func (m *Manager) release(cam *cameraState) {
	m.releaseDemand(cam, false)
}

func (m *Manager) releaseDemand(cam *cameraState, preparation bool) {
	cam.pumpMu.Lock()
	defer cam.pumpMu.Unlock()
	m.mu.Lock()
	if preparation {
		cam.preparing--
		// A remaining viewer can still use the early reader, including
		// a keyframe just before recovery takes over. The original
		// publisher keeps its full grace even after a canceled start.
	}
	if cam.viewRefs > 0 {
		cam.viewRefs--
	}
	// Only commit the preview when startup holds are the sole demand.
	// An existing app still needs the selected publisher's full grace.
	if r := cam.recovery; !preparation && !m.containerUse && cam.viewRefs == cam.preparing && cam.preparing > 0 && cam.readyClosed &&
		r != nil && r.attempts == 0 && len(r.previews) == 1 {
		p := r.previews[0]
		m.acceptWriterLocked(cam, p, p.lastFrame, p.h264.inSync)
	}
	wanted := cam.viewRefs > 0 || m.containerUse
	if !wanted {
		m.unsubscribeLocked(cam)
		m.closeWriterLocked(cam)
	}
	m.mu.Unlock()
}

func (m *Manager) EnsureNodes(ctx context.Context) {
	if m.loopback == nil {
		return
	}
	for _, cam := range m.List() {
		if err := m.loopback.EnsureNode(ctx, cam.ID, nameForNode(cam.Name, cam.ID)); err != nil {
			m.logger.Debug("ensuring ROS 2 camera loopback failed", zap.Uint32("camera_id", cam.ID), zap.Error(err))
		}
	}
}

// PrepareContainer holds demand through handoff, even when the first-frame
// wait expires. Dropping the last reference would cancel publisher recovery
// and wait for an in-flight write on the container start path.
func (m *Manager) PrepareContainer(ctx context.Context) func() {
	if m.loopback == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, containerWait)
	defer cancel()

	// Discovery and container creation provision nodes. Start all existing
	// feeds before waiting for any one of them, using the same reader and
	// readiness signal as Acquire. Never load a kernel module during start.
	var held []*cameraState
	m.mu.Lock()
	for _, cam := range m.cameras {
		if !cam.active {
			continue
		}
		if _, ok := m.loopback.NodePath(cam.ID); !ok {
			continue
		}
		cam.viewRefs++
		if err := m.ensureSubscribedLocked(cam); err != nil {
			cam.viewRefs--
			m.logger.Debug("subscribing to ROS 2 camera before start failed", zap.Uint32("camera_id", cam.ID), zap.Error(err))
			continue
		}
		cam.preparing++
		held = append(held, cam)
	}
	m.mu.Unlock()
	if len(held) == 0 {
		return nil
	}
	release := sync.OnceFunc(func() {
		for _, cam := range held {
			m.releaseDemand(cam, true)
		}
	})

	// Give the selected writers the first chance, then use idle readers
	// for one probe window. Never move a pending viewer's rotation timer.
	probe := time.After(containerWait - writerProbe)

	// Recheck the whole set after waking. A previously ready publisher
	// may have restarted while a different camera was still silent.
	for {
		var pending <-chan struct{}
		m.mu.Lock()
		for _, cam := range held {
			if !cam.readyClosed {
				pending = cam.ready
				break
			}
		}
		m.mu.Unlock()
		if pending == nil {
			return release
		}
		select {
		case <-pending:
		case <-probe:
			probe = nil
			m.mu.Lock()
			for _, cam := range held {
				m.prepareBackupsLocked(cam)
			}
			m.mu.Unlock()
		case <-ctx.Done():
			m.logger.Debug("ROS 2 camera preparation ended before all writers were ready", zap.Error(ctx.Err()))
			return release
		}
	}
}

func (m *Manager) SetContainerConsumers(names []string) {
	m.mu.Lock()
	m.containerUse = len(names) != 0
	wanted := m.containerUse
	cameras := make([]*cameraState, 0, len(m.cameras))
	for _, cam := range m.cameras {
		if cam.active {
			cameras = append(cameras, cam)
		}
	}
	m.mu.Unlock()
	if wanted {
		for _, cam := range cameras {
			if err := m.ensureSubscribed(cam); err != nil {
				m.logger.Debug("subscribing to ROS 2 camera failed", zap.Uint32("camera_id", cam.ID), zap.Error(err))
			}
		}
	} else {
		for _, cam := range cameras {
			cam.pumpMu.Lock()
			m.mu.Lock()
			if cam.viewRefs == 0 {
				m.unsubscribeLocked(cam)
				m.closeWriterLocked(cam)
			}
			m.mu.Unlock()
			cam.pumpMu.Unlock()
		}
	}
}

func (m *Manager) Shutdown() {
	m.reconcileMu.Lock()
	m.cancel()
	m.stopStaleParticipants(nil)
	m.reconcileMu.Unlock()
	m.wg.Wait()
	if m.ownPool {
		_ = m.pool.Close()
	}
	m.mu.Lock()
	cameras := make([]*cameraState, 0, len(m.cameras))
	for _, cam := range m.cameras {
		cameras = append(cameras, cam)
	}
	m.mu.Unlock()
	for _, cam := range cameras {
		cam.pumpMu.Lock()
		m.mu.Lock()
		if cam.writer != nil {
			_ = cam.writer.Close()
			cam.writer = nil
		}
		m.mu.Unlock()
		cam.pumpMu.Unlock()
	}
}
