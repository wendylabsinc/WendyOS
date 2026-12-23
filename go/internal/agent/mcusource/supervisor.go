package mcusource

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/audioloop"
	"github.com/wendylabsinc/wendy/go/internal/agent/camera"
	"github.com/wendylabsinc/wendy/go/internal/agent/ipcam"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2camera"
	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
	"github.com/wendylabsinc/wendy/go/internal/cli/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
	"go.uber.org/zap"
	"golang.org/x/sync/semaphore"
)

// Loopback is the subset of ipcam.Loopback the supervisor needs.
type Loopback interface {
	EnsureNode(ctx context.Context, id uint32, label string) error
	NodePath(id uint32) (string, bool)
	RemoveCamera(id uint32)
}

// AudioLoop is the subset of audioloop.Manager the supervisor needs to fan
// microphone channels out to snd-aloop PCM sinks.
type AudioLoop interface {
	ReleaseSource(sourceAssetID int32)
	Allocate(sourceAssetID int32, channelID uint32, sensorName string) (int, error)
	OpenWriter(ctx context.Context, sub int, f audioloop.PCMFormat) (audioloop.AudioWriter, error)
}

// Supervisor runs one reconcile goroutine per pairing: dial the source, mount
// its camera, microphone and generic channels, and pump frames with backoff.
type Supervisor struct {
	mountLens     func(string, *sensorlinkpb.VideoFormat) func()
	generic       GenericSink
	logger        *zap.Logger
	lb            Loopback
	transportFor  TransportFactory
	newWriter     func(path string) ros2camera.CameraWriter
	audioLoop     AudioLoop
	resolveSource SourceResolver
	meshSources   meshSources
	newFrameClock func(opened time.Time) FrameClock

	statusMu  sync.Mutex
	connected map[string]bool

	nodeIDsMu sync.Mutex
	nodeIDs   map[string]uint32 // "pairing key:channelID" -> MCU-band node id
}

// GenericSink receives complete, opaque samples. Authentication and source
// lifetime stay with the supervisor; interpretation belongs to consuming apps.
// Mount returns only accepted channels, a publisher and an idempotent release
// function. Rejected channels must not be subscribed upstream.
type GenericSink interface {
	Mount(SensorPairing, []*sensorlinkpb.SensorDescriptor) ([]uint32, func(*sensorlink.SensorFrame) bool, func())
}

// ClockedGenericSink is a GenericSink that can place a source's samples by
// the pings the source answered. MountClocked also returns the function that
// takes those; the supervisor hands it to a transport that pings.
type ClockedGenericSink interface {
	GenericSink
	MountClocked(SensorPairing, []*sensorlinkpb.SensorDescriptor) ([]uint32, func(*sensorlink.SensorFrame) bool, func(), func(sensorlink.ClockBracket))
}

func mountGeneric(sink GenericSink, p SensorPairing, descriptors []*sensorlinkpb.SensorDescriptor) ([]uint32, func(*sensorlink.SensorFrame) bool, func(), func(sensorlink.ClockBracket)) {
	if clocked, ok := sink.(ClockedGenericSink); ok {
		return clocked.MountClocked(p, descriptors)
	}
	accepted, publish, release := sink.Mount(p, descriptors)
	return accepted, publish, release, nil
}

// SetCameraLensMount installs the publisher for frame-confirmed nominal lenses.
// Set it before starting pairings.
func (s *Supervisor) SetCameraLensMount(mount func(string, *sensorlinkpb.VideoFormat) func()) {
	s.mountLens = mount
}

// SetGenericSink must be called before starting pairings.
func (s *Supervisor) SetGenericSink(sink GenericSink) { s.generic = sink }

// FrameClock places the time a source stamped a camera frame with on this
// device's clock, from the frames' arrivals and from the pings the source
// answered. Place reports placed false for a frame it has no source time for,
// and returns its arrival. within is how well taken is known, and echoed
// whether it rests on a ping the source answered.
type FrameClock interface {
	Bracketed(sensorlink.ClockBracket)
	Place(tsUs uint64, arrival time.Time, period time.Duration) (taken time.Time, within time.Duration, echoed, placed bool)
}

// SetFrameClocks must be called before starting pairings. newClock makes the
// clock of one camera channel for one connection, started at the time given.
// Without it a camera frame is timed by its arrival.
func (s *Supervisor) SetFrameClocks(newClock func(opened time.Time) FrameClock) {
	s.newFrameClock = newClock
}

// SourceResolver locates the current endpoints for a saved source identity.
// Resolution is repeated on reconnect; addresses are never persisted.
type SourceResolver func(context.Context, SensorPairing) ([]string, bool)

// SetSourceResolver installs network-specific discovery before pairings start.
// Nil keeps the normal physical-LAN discovery path.
func (s *Supervisor) SetSourceResolver(resolve SourceResolver) {
	s.resolveSource = resolve
	s.meshSources = nil
}

// transportFor is called for each connection attempt (not cached) so each
// pairing's mTLS handshake pins that specific source's identity,
// mirroring mesh_dialer.go's per-target pinning — a single shared transport
// cannot do that across pairings with different source identities.
func NewSupervisor(logger *zap.Logger, lb Loopback, transportFor TransportFactory, newWriter func(path string) ros2camera.CameraWriter, audioLoop AudioLoop) *Supervisor {
	return &Supervisor{logger: logger, lb: lb, transportFor: transportFor, newWriter: newWriter, audioLoop: audioLoop, nodeIDs: make(map[string]uint32), connected: make(map[string]bool)}
}

// IsConnected reports whether the current stream has delivered a frame to a
// mounted sensor. A retrying supervisor alone is not a live connection.
func (s *Supervisor) IsConnected(sourceAssetID int32) bool {
	return s.IsPairingConnected(SensorPairing{SourceAssetID: sourceAssetID})
}

func (s *Supervisor) IsPairingConnected(p SensorPairing) bool {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	return s.connected[p.Key()]
}

// CameraIdentities maps mounted nodes to their source principal and channel.
// Node numbers are allocated in connection order and can change after restart;
// consumers such as site models must persist this identity instead.
func (s *Supervisor) CameraIdentities() map[uint32]string {
	s.nodeIDsMu.Lock()
	defer s.nodeIDsMu.Unlock()
	out := make(map[uint32]string, len(s.nodeIDs))
	for key, id := range s.nodeIDs {
		if _, exists := s.lb.NodePath(id); exists {
			out[id] = "sensorlink:" + key
		}
	}
	return out
}

func (s *Supervisor) setConnected(p SensorPairing, connected bool) {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	if connected {
		s.connected[p.Key()] = true
	} else {
		delete(s.connected, p.Key())
	}
}

// nodeID returns a stable MCU-band node id for (sourceAssetID, channelID),
// allocating the lowest free id in the band on first use. Reusing the same
// key across reconnects (even after the source reorders its manifest) always
// returns the same id, and different sources never collide on one id.
func (s *Supervisor) nodeID(sourceAssetID int32, channelID uint32) (uint32, error) {
	return s.nodeIDForKey((SensorPairing{SourceAssetID: sourceAssetID}).Key(), channelID)
}

func (s *Supervisor) nodeIDForKey(sourceKey string, channelID uint32) (uint32, error) {
	key := fmt.Sprintf("%s:%d", sourceKey, channelID)
	s.nodeIDsMu.Lock()
	defer s.nodeIDsMu.Unlock()
	if id, ok := s.nodeIDs[key]; ok {
		return id, nil
	}
	used := make(map[uint32]bool, len(s.nodeIDs))
	for _, id := range s.nodeIDs {
		used[id] = true
	}
	for id := uint32(ipcam.MCUBandStart); id <= ipcam.MCUBandEnd; id++ {
		if !used[id] {
			s.nodeIDs[key] = id
			return id, nil
		}
	}
	return 0, fmt.Errorf("mcusource: MCU node band [%d,%d] exhausted", ipcam.MCUBandStart, ipcam.MCUBandEnd)
}

// releaseSource runs only after the pairing's supervisor has exited. Camera
// nodes still held open by consumers remain reserved if removal fails, so a
// different source cannot reuse a node that still belongs to the old one.
func (s *Supervisor) releaseSource(sourceAssetID int32) {
	s.releasePairing(SensorPairing{SourceAssetID: sourceAssetID})
}

func (s *Supervisor) releasePairing(p SensorPairing) {
	if s.audioLoop != nil {
		if p.SourcePrincipalURI == "" {
			s.audioLoop.ReleaseSource(p.SourceAssetID)
		} else if loop, ok := s.audioLoop.(interface{ ReleasePrincipal(string) }); ok {
			loop.ReleasePrincipal(p.SourcePrincipalURI)
		}
	}
	s.nodeIDsMu.Lock()
	defer s.nodeIDsMu.Unlock()
	prefix := p.Key() + ":"
	for key, id := range s.nodeIDs {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		s.lb.RemoveCamera(id)
		if _, exists := s.lb.NodePath(id); !exists {
			delete(s.nodeIDs, key)
		}
	}
}

const (
	backoffBase = 1 * time.Second
	backoffCap  = 30 * time.Second
	// idleBackoffCap bounds retries of a source that answers but offers
	// nothing this device can mount: each retry costs the source a full
	// handshake, and such a source rarely gains a channel soon.
	idleBackoffCap  = 5 * time.Minute
	maxBackoffLevel = 9
)

// errNothingToMount reports a source that answered with no camera,
// microphone or generic channel this device can mount.
var errNothingToMount = errors.New("source offers no channel this device can mount")

func backoffDelay(level int, idle bool) time.Duration {
	limit := backoffCap
	if idle {
		limit = idleBackoffCap
	}
	d := backoffBase << level
	if d > limit || d <= 0 {
		return limit
	}
	return d
}

// retrySchedule gives an idle source its own level, so a streak of failures
// does not make the first idle check wait the longest idle delay.
type retrySchedule struct{ level, idleLevel int }

func (r *retrySchedule) next(idle bool) time.Duration {
	level := &r.level
	if idle {
		level = &r.idleLevel
	} else {
		r.idleLevel = 0
	}
	d := backoffDelay(*level, idle)
	if *level < maxBackoffLevel {
		*level++
	}
	return d
}

// reset follows a stream that delivered frames.
func (r *retrySchedule) reset() { *r = retrySchedule{} }

// During a failed discovery backoff, check only the local mesh projection.
// A newly usable route gets one early LAN-first lookup. If it disappears
// during that lookup, keep the original deadline even if it flaps again.
func (s *Supervisor) retryDiscovery(ctx context.Context, p SensorPairing, deadline time.Time) ([]string, bool) {
	const interval = time.Second
	for s.meshSources.supports(p) && time.Until(deadline) > interval {
		select {
		case <-ctx.Done():
			return nil, false
		case <-time.After(interval):
		}
		if ctx.Err() != nil {
			return nil, false
		}
		if len(s.meshSources.addresses(p)) == 0 {
			continue
		}
		if addresses, ok := s.meshSources.resolve(ctx, p, resolvePairingLANAddrs, true); ok {
			return addresses, true
		}
		break
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Until(deadline)):
	}
	return nil, false
}

// RunPairing reconciles a single pairing until ctx is cancelled.
//
// addr decides the dial target for every (re)connect. A non-empty addr is an
// explicitly-pinned target (a caller that wants this exact address) and is
// reused unchanged for the life of the pairing. An empty addr is the dynamic,
// identity-resolved case — the common `device pair` path, which sends no
// address — and is RE-resolved by asset id (via the resolveLANAddrs seam)
// before every attempt: when the source's address changes (e.g. a Mac
// rejoins WiFi with a new IP), the next reconnect re-browses mDNS and dials
// the source's CURRENT address instead of forever redialing the stale one.
func (s *Supervisor) RunPairing(ctx context.Context, p SensorPairing, addr string) error {
	return s.runPairing(ctx, p, addr, addr != "")
}

func (s *Supervisor) runPairing(ctx context.Context, p SensorPairing, addr string, pinned bool) error {
	var retry retrySchedule
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var scheduledRetry time.Time
		dialAddrs := []string{addr}
		if !pinned && addr == "" {
			rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
			resolve := s.resolveSource
			if resolve == nil {
				resolve = resolvePairingLANAddrs
			}
			resolved, ok := resolve(rctx, p)
			rcancel()
			if !ok {
				s.logger.Warn("sensor source not currently reachable, retrying", zap.String("source", p.Key()))
				scheduledRetry = time.Now().Add(retry.next(false))
				resolved, ok = s.retryDiscovery(ctx, p, scheduledRetry)
			}
			if !ok || ctx.Err() != nil {
				continue
			}
			dialAddrs = resolved
		}
		if !pinned {
			// A picker address is a first-attempt hint. Subsequent attempts
			// resolve the saved identity again, including its current port.
			addr = ""
		}
		var pending *meshRetry
		if !scheduledRetry.IsZero() {
			pending = &meshRetry{at: scheduledRetry}
		}
		delivered, err := s.streamAddresses(ctx, p, dialAddrs, pending, time.Time{})
		if pending != nil && pending.retry && ctx.Err() == nil {
			if len(pending.replacement) == 0 {
				// Discovery found no current target or setup outlasted the lookup.
				continue
			}
			scheduledRetry = time.Time{}
			delivered, err = s.streamAddresses(ctx, p, pending.replacement, nil, pending.connectBy)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if delivered {
			// A healthy stream delivered at least one frame before ending;
			// don't let a brief drop after hours of good streaming pay the
			// full climbed-up backoff (up to backoffCap) to reconnect.
			retry.reset()
		}
		idle := errors.Is(err, errNothingToMount)
		var delay time.Duration
		if !scheduledRetry.IsZero() && !delivered && !idle {
			// A route can return before its service is listening. A failed
			// early attempt must not consume the scheduled discovery retry.
			delay = time.Until(scheduledRetry)
		} else {
			delay = retry.next(idle)
		}
		if idle {
			s.logger.Info("sensor source offers nothing to mount; checking again later",
				zap.String("source", p.Key()), zap.Duration("retry_in", delay))
		} else if err != nil {
			s.logger.Warn("sensor source stream ended", zap.String("source", p.Key()), zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// A principal-based LAN browse returns at most one address. After that
// attempt, any remaining candidates must come from the live signed projection:
// the first handshake may have occupied the entire native setup budget.
func (s *Supervisor) streamAddresses(ctx context.Context, p SensorPairing, addresses []string, pending *meshRetry, connectBy time.Time) (delivered bool, err error) {
	refreshMesh := len(addresses) > 1 && s.meshSources.supports(p)
	for len(addresses) > 0 {
		address := addresses[0]
		if pending != nil && !pending.at.IsZero() {
			delivered, err = s.streamEarly(ctx, p, address, pending)
		} else if !connectBy.IsZero() {
			// Limit only the repeated LAN handshake. A successful stream
			// and any subsequent mesh candidate keep their own lifetimes.
			setup, cancel := context.WithDeadline(ctx, connectBy)
			delivered, err = s.streamWithSetup(ctx, setup, p, address)
			cancel()
			connectBy = time.Time{}
		} else {
			delivered, err = s.streamOnce(ctx, p, address)
		}
		if err == errWaitForScheduledRetry {
			// The same camera mode would be selected on every route.
			return false, nil
		}
		// A source with nothing to mount was reached; its other
		// addresses lead to the same answer at the cost of a handshake.
		if delivered || ctx.Err() != nil || errors.Is(err, errNothingToMount) {
			break
		}
		if pending != nil && (pending.retry || errors.Is(err, errMixedSensorStartup)) {
			break
		}
		addresses = addresses[1:]
		if refreshMesh {
			addresses = slices.DeleteFunc(s.meshSources.addresses(p), func(a string) bool { return a == address })
			refreshMesh = false
		}
	}
	return delivered, err
}

// meshRetry keeps the scheduled LAN-first lookup while an early connection
// is pending. Only the pairing loop owns the transports.
type meshRetry struct {
	at          time.Time
	retry       bool
	replacement []string  // nil if the scheduled result is too old to dial
	connectBy   time.Time // optional deadline for a repeated LAN handshake
}

// Match the loopback camera startup window in ros2camera.Manager.Acquire.
// The Subscribe RPC deadline only covers the acknowledgement. Repeating a
// routed handshake can cost another 30 seconds before a frame can arrive.
const earlyFirstSampleTimeout = 15 * time.Second

// Use the shared camera's pixel budget in any orientation until discovery
// finishes. Ordinary subscriptions forward compressed pictures of every size.
const earlyJPEGPixelBudget = 4096 * 2160

// Restarting a late connection costs another full handshake. Share the
// buffer space of one worst-case 4K decode across larger first pictures:
// four planes, four int32 coefficients per pixel and a converted CMYK image.
const largeJPEGBufferBytes = earlyJPEGPixelBudget * (4 + 4*4 + 4)

var largeJPEGDecodes = semaphore.NewWeighted(largeJPEGBufferBytes)

var errWaitForScheduledRetry = errors.New("camera requires the scheduled subscription")

type earlyStream struct {
	lookupDone  atomic.Bool          // scheduled discovery finished
	firstSample *time.Timer          // armed only while a continuous subscription is open
	waiting     map[uint32]time.Time // zero until first write, then the unverified camera's deadline
	connected   bool                 // transport connected, channel setup may still fail
	keep        func()               // disarm the scheduled retry
}

// Only the stream loop touches waiting. A verified delivery clears the
// channel. A picture too large to decode locally can still be forwarded,
// but a successful write only extends that camera's silence deadline.
func (e *earlyStream) wrote(id uint32, unverified bool) {
	previous := e.waiting[id]
	if unverified {
		now := time.Now()
		if !previous.IsZero() && !now.Before(previous) {
			return // Don't extend an expired silence deadline.
		}
		e.waiting[id] = now.Add(earlyFirstSampleTimeout)
	} else {
		delete(e.waiting, id)
	}
	if len(e.waiting) == 0 {
		e.keep()
		return
	}

	// A zero entry still needs the original timer. Once all channels
	// have written, watch the earliest outstanding silence deadline.
	var next time.Time
	for _, deadline := range e.waiting {
		if !deadline.After(previous) {
			return
		}
		if next.IsZero() || deadline.Before(next) {
			next = deadline
		}
	}
	e.firstSample.Reset(time.Until(next))
}

// Keep the scheduled discovery until every continuous channel has delivered
// or an event-only subscription succeeds.
// In particular, a successful handshake can still be followed by a failed
// manifest or subscription while discovery is refreshing the fallback.
func (s *Supervisor) streamEarly(ctx context.Context, p SensorPairing, addr string, pending *meshRetry) (bool, error) {
	due := pending.at
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	watch, stop := context.WithCancel(ctx)
	defer stop()
	// Either the last missing sample or the scheduled retry wins, never both.
	var decide sync.Once
	early := &earlyStream{
		firstSample: time.NewTimer(0),
		keep:        func() { decide.Do(stop) },
	}
	early.firstSample.Stop()
	var confirmedLAN bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-watch.Done():
			return
		case <-time.After(time.Until(due)):
			// One scheduled lookup covers the whole attempt. If this
			// candidate fails later, the fallback must not restart it.
			pending.at = time.Time{}
		}
		lookup, end := context.WithTimeout(watch, 5*time.Second)
		resolve := newSourceResolver(s.meshSources, func(ctx context.Context, pair SensorPairing) ([]string, bool) {
			lan, ok := resolvePairingLANAddrs(ctx, pair)
			confirmedLAN = ok && slices.Contains(lan, addr)
			return lan, ok
		})
		current, _ := resolve(lookup, p)
		end()
		if watch.Err() != nil {
			return
		}
		// With no better address, keep setup unless a subscription was
		// already waiting for data when discovery finished (Stop succeeds).
		// A confirmed LAN failure belongs to the pairing loop even if setup
		// ended mid-browse, so both orderings use the same retry budget.
		unchanged := len(current) == 0 || current[0] == addr
		early.lookupDone.Store(true)
		if unchanged && (confirmedLAN || attempt.Err() == nil) && !early.firstSample.Stop() {
			select {
			case <-watch.Done():
				return
			case <-attempt.Done():
				return
			case <-early.firstSample.C:
				current = nil
			}
		}
		decide.Do(func() {
			pending.retry = true
			pending.replacement = current
			cancel()
		})
	}()
	// A temporary refusal or EOF can arrive even after discovery finishes.
	// Preserve one full subscription attempt before streamOnce can fall
	// back to media only.
	delivered, err := s.streamPairing(attempt, attempt, p, addr, s.generic, early)
	// A channel that wrote compressed pictures earns normal reconnect
	// backoff even while its silence guard is armed. A partial stream
	// must still leave the scheduled retry available.
	for _, deadline := range early.waiting {
		if deadline.IsZero() {
			delivered = false
			break
		}
	}
	// If setup failed during the browse, use its result even if the same
	// address is still preferred. Close the old transport before redialing.
	if delivered || errors.Is(err, errNothingToMount) || time.Now().Before(due) {
		early.keep()
	}
	cancel()
	<-done
	// A recovering source can drop the handshake as well as the manifest
	// or subscription. An interrupted principal handshake gets the same
	// deadline as the scheduled attempt, even if the early dial was slow.
	// A timed-out connection goes straight to the fallback.
	// A camera deferred before discovery may finish closing after the
	// scheduled lookup. Fall back using the current mesh projection.
	if (confirmedLAN || err == errWaitForScheduledRetry) && ctx.Err() == nil {
		decide.Do(func() {
			if !early.connected && err != errWaitForScheduledRetry {
				deadline := due.Add(liteclient.SensorSourceSetupTimeout)
				var network net.Error
				if !time.Now().Before(deadline) || failure.Describe(err).Remedy != failure.Retry ||
					(errors.As(err, &network) && network.Timeout()) {
					return
				}
				pending.connectBy = deadline
			}
			pending.retry = true
			pending.replacement = s.meshSources.addresses(p)
			if confirmedLAN {
				pending.replacement = append([]string{addr}, pending.replacement...)
			}
		})
	}
	return delivered, err
}

var errMixedSensorStartup = errors.New("combined media and generic sensor stream did not start")

// streamOnce tries the combined subscription, then preserves media on a clean
// connection if the combined stream fails to start.
func (s *Supervisor) streamOnce(ctx context.Context, p SensorPairing, addr string) (bool, error) {
	return s.streamWithSetup(ctx, ctx, p, addr)
}

func (s *Supervisor) streamWithSetup(ctx, setup context.Context, p SensorPairing, addr string) (bool, error) {
	delivered, err := s.streamPairing(ctx, setup, p, addr, s.generic, nil)
	if !errors.Is(err, errMixedSensorStartup) || ctx.Err() != nil {
		return delivered, err
	}
	s.logger.Warn("Retrying sensor source with media only", zap.String("source", p.Key()), zap.Error(err))
	return s.streamPairing(ctx, ctx, p, addr, nil, nil)
}

// streamPairing connects, mounts supported channels and copies frames.
// delivered reports whether at least one frame was written, so the caller
// can reset its reconnect backoff after a stream that was actually healthy.
func (s *Supervisor) streamPairing(ctx, setup context.Context, p SensorPairing, addr string, genericSink GenericSink, early *earlyStream) (delivered bool, err error) {
	s.setConnected(p, false)
	defer s.setConnected(p, false)
	tr, err := s.transportFor(p, addr)
	if err != nil {
		return false, fmt.Errorf("mcusource: resolving transport for source %s: %w", p.Key(), err)
	}
	defer tr.Close()
	// WendyCom keeps one connection for the manifest and stream. Its TLS and
	// protocol handshakes have their own timeout, separate from the manifest
	// round trip, which starts once the connection is ready.
	if connector, ok := tr.(interface{ Connect(context.Context) error }); ok {
		if err := connector.Connect(setup); err != nil {
			return false, err
		}
		if early != nil {
			early.connected = true
		}
	}
	// Peek the manifest first (subscribe to nothing) to learn the channels.
	manifestCtx, cancelManifest := context.WithTimeout(ctx, 3*time.Second)
	manifest, err := tr.FetchManifest(manifestCtx)
	cancelManifest()
	if err != nil {
		return false, err
	}
	cams := cameraChannels(manifest, p.SensorAllowlist)
	mics := microphoneChannels(manifest, p.SensorAllowlist)
	var generic []*sensorlinkpb.SensorDescriptor
	if genericSink != nil {
		counts := make(map[uint32]int)
		for _, ch := range manifest.GetSensors() {
			counts[ch.GetChannelId()]++
		}
		for _, ch := range manifest.GetSensors() {
			if ValidGenericDescriptor(ch) && counts[ch.ChannelId] == 1 && (len(p.SensorAllowlist) == 0 || contains(p.SensorAllowlist, ch.Name)) {
				generic = append(generic, ch)
			}
		}
		sort.Slice(generic, func(i, j int) bool { return generic[i].ChannelId < generic[j].ChannelId })
	}
	// Lite channels sharing an input are mutually exclusive, including camera
	// and microphone channels. Prefer cameras, then the lowest channel ID so
	// manifest reordering does not change the selected mode. Older agent-hosted
	// sources leave every input ID at zero despite supporting concurrent streams.
	exclusiveInputs := p.Transport == "wendycom"
	if exclusiveInputs {
		sort.Slice(cams, func(i, j int) bool { return cams[i].ChannelId < cams[j].ChannelId })
		sort.Slice(mics, func(i, j int) bool { return mics[i].ChannelId < mics[j].ChannelId })
	}
	if len(cams) == 0 && len(mics) == 0 && len(generic) == 0 {
		return false, errNothingToMount
	}

	// Assign a stable per-(source,channel) MCU-band node id to each camera
	// channel, and a snd-aloop subdevice to each microphone channel.
	writers := make(map[uint32]ros2camera.CameraWriter, len(cams))
	defer func() {
		for _, w := range writers {
			w.Close()
		}
	}()
	audioWriters := make(map[uint32]audioloop.AudioWriter, len(mics))
	defer func() {
		for _, aw := range audioWriters {
			aw.Close()
		}
	}()
	lensObservers := make(map[uint32]func([]byte))
	clocks := make(map[uint32]FrameClock, len(cams))
	subs := make([]uint32, 0, len(cams)+len(mics))
	usedInputs := make(map[uint32]bool)
	for _, ch := range cams {
		if exclusiveInputs && usedInputs[ch.InputId] {
			continue
		}
		id, err := s.nodeIDForKey(p.Key(), ch.ChannelId)
		if err != nil {
			s.logger.Warn("skipping sensor channel", zap.String("source", p.Key()), zap.Uint32("channel", ch.ChannelId), zap.Error(err))
			continue
		}
		if err := s.lb.EnsureNode(ctx, id, nodeLabel(p, ch)); err != nil {
			// Per-channel isolation: a camera that can't be mounted (e.g. the
			// consumer kernel lacks v4l2loopback) must not tear down the whole
			// pairing — skip it so other sensors (mic) still mount.
			s.logger.Warn("skipping camera channel (loopback node unavailable)", zap.String("source", p.Key()), zap.Uint32("channel", ch.ChannelId), zap.Error(err))
			continue
		}
		video := ch.GetVideo()
		// Leave large cameras to the scheduled attempt when it can still
		// start on time. If setup outlasted discovery, check the actual
		// picture on this connection before paying for another handshake.
		if early != nil && !early.lookupDone.Load() && video.Codec == sensorlinkpb.VideoFormat_MJPEG &&
			uint64(video.Width)*uint64(video.Height) > earlyJPEGPixelBudget {
			return false, errWaitForScheduledRetry
		}
		path, _ := s.lb.NodePath(id)
		writers[ch.ChannelId] = s.newWriter(path)
		if s.mountLens != nil && video.GetCodec() == sensorlinkpb.VideoFormat_MJPEG &&
			video.GetNominalHorizontalFovDeg() > 0 && video.GetNominalHorizontalFovDeg() < 180 {
			stableID := fmt.Sprintf("sensorlink:%s:%d", p.Key(), ch.ChannelId)
			var release func()
			defer func() {
				if release != nil {
					release()
				}
			}()
			lensObservers[ch.ChannelId] = func(data []byte) {
				cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
				if err != nil {
					return
				}
				if cfg.Width == int(video.GetWidth()) && cfg.Height == int(video.GetHeight()) {
					if release == nil {
						release = s.mountLens(stableID, video)
					}
				} else if release != nil {
					release()
					release = nil
				}
			}
		}
		if s.newFrameClock != nil {
			clocks[ch.ChannelId] = s.newFrameClock(time.Now())
		}
		subs = append(subs, ch.ChannelId)
		usedInputs[ch.InputId] = true
	}
	for _, ch := range mics {
		if exclusiveInputs && usedInputs[ch.InputId] {
			continue
		}
		sub, err := s.allocateAudio(p, ch.ChannelId, ch.GetName())
		if err != nil {
			s.logger.Warn("skipping sensor channel", zap.String("source", p.Key()), zap.Uint32("channel", ch.ChannelId), zap.Error(err))
			continue
		}
		aw, err := s.audioLoop.OpenWriter(ctx, sub, audioloop.PCMFormat{SampleRate: ch.GetAudio().GetSampleRate(), Channels: ch.GetAudio().GetChannels()})
		if err != nil {
			// Per-channel isolation: a mic that can't be mounted (e.g. no
			// snd-aloop) must not tear down the pairing — skip it.
			s.logger.Warn("skipping microphone channel (audio loopback unavailable)", zap.String("source", p.Key()), zap.Uint32("channel", ch.ChannelId), zap.Error(err))
			continue
		}
		audioWriters[ch.ChannelId] = aw
		subs = append(subs, ch.ChannelId)
		usedInputs[ch.InputId] = true
	}
	mediaCount := len(subs)
	if early != nil {
		early.waiting = make(map[uint32]time.Time, mediaCount)
		for _, id := range subs {
			early.waiting[id] = time.Time{}
		}
	}
	selectedGeneric := make([]*sensorlinkpb.SensorDescriptor, 0, len(generic))
	for _, ch := range generic {
		if exclusiveInputs && usedInputs[ch.InputId] {
			continue
		}
		usedInputs[ch.InputId] = true
		selectedGeneric = append(selectedGeneric, ch)
	}
	var genericSamples map[uint32]uint32
	var publishGeneric func(*sensorlink.SensorFrame) bool
	var clocked []func(sensorlink.ClockBracket)
	for _, clock := range clocks {
		clocked = append(clocked, clock.Bracketed)
	}
	if len(selectedGeneric) > 0 {
		var accepted []uint32
		var release func()
		var bracketed func(sensorlink.ClockBracket)
		accepted, publishGeneric, release, bracketed = mountGeneric(genericSink, p, selectedGeneric)
		if bracketed != nil {
			clocked = append(clocked, bracketed)
		}
		subs = append(subs, accepted...)
		defer release()
		genericSamples = make(map[uint32]uint32, len(accepted))
		for _, id := range accepted {
			genericSamples[id] = 0
		}
		for _, ch := range selectedGeneric {
			if _, ok := genericSamples[ch.ChannelId]; ok {
				genericSamples[ch.ChannelId] = ch.GetSensor().GetSampleBytes()
				if early != nil && ch.GetSensor().GetRateHz() > 0 {
					early.waiting[ch.ChannelId] = time.Time{}
				}
			}
		}
	}
	if len(subs) == 0 {
		return false, nil
	}
	if pinging, ok := tr.(clockTransport); ok && len(clocked) > 0 {
		pinging.setClockBrackets(func(b sensorlink.ClockBracket) {
			for _, take := range clocked {
				take(b)
			}
		})
	}
	mixed := mediaCount > 0 && len(genericSamples) > 0

	var latest []uint32
	for _, ch := range cams {
		// H.264 frames can depend on earlier frames. Only independent JPEG
		// frames may replace pending frames, and only for mounted cameras.
		if writers[ch.ChannelId] != nil && ch.GetVideo().Codec == sensorlinkpb.VideoFormat_MJPEG {
			latest = append(latest, ch.ChannelId)
		}
	}
	nextFrame, queue, closeStream, err := streamLiveFrames(ctx, tr, subs, latest, genericSamples)
	if err != nil {
		if mixed {
			return false, fmt.Errorf("%w: %w", errMixedSensorStartup, err)
		}
		return false, err
	}
	closeStream = sync.OnceValue(closeStream)
	defer closeStream()
	if early != nil {
		if len(early.waiting) > 0 {
			// A mixed stream can close before its first sample. Its
			// timeout belongs only to this subscription.
			early.firstSample.Reset(earlyFirstSampleTimeout)
			defer early.firstSample.Stop()
		} else {
			// A zero-rate event source can legitimately stay quiet.
			early.keep()
		}
	}
	// Close the upstream stream on cancellation to interrupt an idle read
	// and unblock transports whose FIFO only wakes on delivery or close.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			closeStream()
		case <-stop:
		}
	}()
	var checkCtx, waitCtx context.Context
	if early != nil && queue != nil && len(latest) > 0 {
		var cancel context.CancelFunc
		checkCtx, cancel = context.WithCancel(ctx)
		waitCtx = queue.untilClosed(checkCtx)
		defer queue.finishChecks()
		defer cancel()
	}
	for {
		item, ok := nextFrame()
		if !ok {
			break
		}
		f := item.SensorFrame
		var pending, unverified bool
		if early != nil {
			_, pending = early.waiting[f.ChannelID]
		}
		if w := writers[f.ChannelID]; w != nil {
			// Read the clock first: the frame is placed by when it arrived.
			arrival := time.Now()
			frame, ok := frameToCamera(f, cams)
			if !ok {
				continue
			}
			if pending && frame.Codec == ros2camera.CodecMJPEG {
				usable := item.usable
				if !item.checkStarted.IsZero() {
					arrival, unverified = item.checkStarted, item.unverified
				} else if checkCtx != nil && needsIsolatedJPEGCheck(frame.Data) {
					if len(subs) > 1 {
						queue.checkJPEG(checkCtx, waitCtx, item, early.lookupDone.Load())
						continue
					}
					usable, unverified = verifyFirstJPEG(checkCtx, waitCtx, frame.Data, early.lookupDone.Load())
				} else {
					usable, unverified = usableFirstJPEG(ctx, frame.Data, early.lookupDone.Load())
				}
				if ctx.Err() != nil {
					return delivered, ctx.Err()
				}
				if !usable {
					// A damaged picture can be followed by good ones on
					// this subscription. Leave the first-sample timer armed.
					continue
				}
			}
			frame.Captured = arrival
			if clock := clocks[f.ChannelID]; clock != nil {
				var period time.Duration
				if frame.FrameRate > 0 {
					period = time.Second / time.Duration(frame.FrameRate)
				}
				frame.Captured, frame.CaptureUncertainty, frame.EchoPlaced, frame.SourceTimed = clock.Place(f.TsUs, arrival, period)
			}
			if observe := lensObservers[f.ChannelID]; observe != nil {
				observe(frame.Data)
			}
			if err := w.WriteFrame(frame); err != nil {
				return delivered, err
			}
		} else if aw := audioWriters[f.ChannelID]; aw != nil {
			if err := aw.WritePCM(f.Payload); err != nil {
				return delivered, err
			}
		} else if publishGeneric == nil || !publishGeneric(f) {
			continue
		}
		if pending {
			early.wrote(f.ChannelID, unverified)
		}
		if !delivered {
			s.setConnected(p, true)
			delivered = true
		}
	}
	// Some transports report refused subscriptions by closing the stream
	// instead of returning an error when it opens.
	if mixed && !delivered && ctx.Err() == nil {
		return false, errMixedSensorStartup
	}
	return delivered, nil
}

// cameraChannels returns only video formats the loopback writer supports.
// Future codecs must not be subscribed to and interpreted as an existing codec.
func cameraChannels(m *sensorlinkpb.SensorManifest, allow []string) []*sensorlinkpb.SensorDescriptor {
	var out []*sensorlinkpb.SensorDescriptor
	for _, d := range m.GetSensors() {
		if _, ok := cameraCodec(d.GetVideo()); !ok {
			continue
		}
		if len(allow) > 0 && !contains(allow, d.Name) {
			continue
		}
		out = append(out, d)
	}
	return out
}

// microphoneChannels returns only signed 16-bit little-endian PCM channels.
// The audio loopback writes PCM directly; compressed and future codecs need a decoder.
func microphoneChannels(m *sensorlinkpb.SensorManifest, allow []string) []*sensorlinkpb.SensorDescriptor {
	var out []*sensorlinkpb.SensorDescriptor
	for _, d := range m.GetSensors() {
		if a := d.GetAudio(); a == nil || a.Codec != sensorlinkpb.AudioFormat_PCM_S16LE {
			continue
		}
		if len(allow) > 0 && !contains(allow, d.Name) {
			continue
		}
		out = append(out, d)
	}
	return out
}

func cameraCodec(v *sensorlinkpb.VideoFormat) (ros2camera.Codec, bool) {
	if v == nil {
		return 0, false
	}
	switch v.Codec {
	case sensorlinkpb.VideoFormat_MJPEG:
		return ros2camera.CodecMJPEG, true
	case sensorlinkpb.VideoFormat_H264:
		return ros2camera.CodecH264, true
	default:
		return 0, false
	}
}

// Only large or unrecognized pictures can need the shared allowance.
// Check the actual dimensions, which can differ from the manifest.
func needsIsolatedJPEGCheck(data []byte) bool {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	_, unsupported := err.(jpeg.UnsupportedError)
	return unsupported || uint64(cfg.Width)*uint64(cfg.Height) > earlyJPEGPixelBudget
}

// A camera can close a truncated scan with an end marker. Check the
// coded blocks when a full decode exceeds the buffer allowance or the
// decoder cannot handle the scan layout or optional segments.
func usableFirstJPEG(ctx context.Context, data []byte, late bool) (usable, unverified bool) {
	return verifyFirstJPEG(ctx, ctx, data, late)
}

// The stream owns the check. The shorter wait ends on peer disconnect,
// so draining a closed queue never waits for another stream's buffers.
func verifyFirstJPEG(ctx, wait context.Context, data []byte, late bool) (usable, unverified bool) {
	if ctx.Err() != nil {
		return false, false
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	_, unsupported := err.(jpeg.UnsupportedError)
	if unsupported {
		// In particular, single-component pictures can use any sampling
		// factor from one to four without changing the order of blocks.
		cfg.Width, cfg.Height = camera.JPEGScanDimensions(data)
	} else if err != nil {
		return false, false
	}
	if cfg.Width == 0 || cfg.Height == 0 {
		return false, false
	}
	// The camera may send larger pictures than its manifest advertised.
	oversized := uint64(cfg.Width)*uint64(cfg.Height) > earlyJPEGPixelBudget
	if oversized && (!late || cfg.Width > 8192 || cfg.Height > 8192) {
		return false, false
	}
	picture, size, requiresScanCheck := camera.JPEGFrameForDecode(data, cfg)
	if picture == nil {
		return false, false
	}
	overBudget := oversized && size > largeJPEGBufferBytes
	scanOnly := overBudget || requiresScanCheck || unsupported
	if scanOnly {
		size = camera.JPEGScanBufferBytes(cfg.Width, cfg.Height)
	}
	if oversized {
		if !largeJPEGDecodes.TryAcquire(size) && largeJPEGDecodes.Acquire(wait, size) != nil {
			return false, false
		}
		defer largeJPEGDecodes.Release(size)
	}
	if scanOnly {
		complete := camera.JPEGScansComplete(ctx, picture, mjpegHuffmanTables())
		// Above the decode budget retain the per-camera silence guard.
		return complete, complete && overBudget
	}
	// Abbreviated MJPEG can omit the standard Huffman tables. Supply them
	// just after SOI for this check only. The frame's own tables override them.
	_, err = jpeg.Decode(io.MultiReader(bytes.NewReader(picture[:2]), bytes.NewReader(mjpegHuffmanTables()), bytes.NewReader(picture[2:])))
	return err == nil, false
}

// The Go JPEG encoder writes the standard Annex K.3 tables for color images.
var mjpegHuffmanTables = sync.OnceValue(func() []byte {
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1)), nil); err != nil {
		return nil
	}
	data := encoded.Bytes()
	dht := bytes.Index(data, []byte{0xff, 0xc4})
	sos := bytes.Index(data, []byte{0xff, 0xda})
	if dht < 0 || sos <= dht {
		return nil
	}
	return data[dht:sos]
})

func frameToCamera(f *sensorlink.SensorFrame, cams []*sensorlinkpb.SensorDescriptor) (ros2camera.Frame, bool) {
	for _, c := range cams {
		if c.GetChannelId() != f.ChannelID {
			continue
		}
		v := c.GetVideo()
		codec, ok := cameraCodec(v)
		if !ok {
			return ros2camera.Frame{}, false
		}
		return ros2camera.Frame{Data: f.Payload, Width: int(v.Width), Height: int(v.Height), Codec: codec,
			Sequence: f.Seq, Sequenced: true, FrameRate: v.Fps}, true
	}
	return ros2camera.Frame{}, false
}

func nodeLabel(p SensorPairing, d *sensorlinkpb.SensorDescriptor) string {
	if p.Name != "" {
		return p.Name + ":" + d.Name
	}
	return d.Name
}

func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

func (s *Supervisor) allocateAudio(p SensorPairing, channel uint32, name string) (int, error) {
	if s.audioLoop == nil {
		return 0, fmt.Errorf("audio loopback unavailable")
	}
	if p.SourcePrincipalURI == "" {
		return s.audioLoop.Allocate(p.SourceAssetID, channel, name)
	}
	loop, ok := s.audioLoop.(interface {
		AllocatePrincipal(string, uint32, string) (int, error)
	})
	if !ok {
		return 0, fmt.Errorf("audio loopback does not support PKI source identities")
	}
	return loop.AllocatePrincipal(p.SourcePrincipalURI, channel, name)
}
