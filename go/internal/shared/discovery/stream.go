package discovery

import (
	"context"
	"errors"
	"log"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// ErrLocalNetworkDenied means the platform denied the app permission to browse.
var ErrLocalNetworkDenied = errors.New("local network access denied")

// LANEventKind classifies a LANEvent emitted by a streaming LAN discovery scan.
type LANEventKind int

const (
	LANCached    LANEventKind = iota // cache entry, not yet verified this run
	LANFound                         // live-confirmed (mDNS resolve or probe)
	LANUpdated                       // an already-emitted device changed
	LANOffline                       // cached entry failed verification
	LANRetracted                     // a listed device is excluded after all; drop its row
)

// LANEvent is a single update emitted while streaming LAN discovery results.
type LANEvent struct {
	Kind   LANEventKind
	Device models.LANDevice
	// Probed: Device's AgentVersion/OS/IsMTLS were confirmed by a live agent
	// probe (not just mDNS TXT records).
	Probed bool
	// ProbeFailed: the agent probe for this live-confirmed device concluded
	// with an error (refused, timed out, TLS rejected). The device is on the
	// network — mDNS just saw it — but nothing answered as an agent, so a
	// surface must stop showing a "verifying" spinner for it. Never set
	// together with Probed. A cached device that was never seen live goes
	// LANOffline instead.
	ProbeFailed bool
	// Supersedes names the cache key of an already-emitted identity this
	// device replaces: the connect-minted, hostname-derived row
	// (cacheConnectSuccess mints ID == DisplayName == hostname) for the same
	// physical device the live sighting just identified by its TXT device id,
	// or the identity the device's service instance announced before it
	// changed its TXT device id (supersedeInstanceOwner). A surface keyed by
	// cache identity must drop that row. One keyed by hostname (the picker)
	// already merges the two when the hostname is the same, and must drop the
	// old row when it is not.
	Supersedes string
}

// LANProber verifies a device by talking to its agent. On success the
// returned device carries refreshed AgentVersion/DeviceType/OS/OSVersion/
// CPUArchitecture and IsMTLS reflecting the actual connection, and the
// PrincipalURI/TenantUUID TLS proved (empty if none). On failure it may carry
// a safe ProbeFailure diagnostic; all other returned fields are ignored.
// It must bound its connection attempts and return when ctx is cancelled.
// The stream supplies the session context without an additional timeout:
// the budget needed for each address and credential belongs to the prober.
type LANProber func(ctx context.Context, dev models.LANDevice) (models.LANDevice, error)

// StreamOptions configures a streaming LAN discovery scan.
type StreamOptions struct {
	// Supplemental streams authenticated mesh presence alongside LAN.
	// These rows are never probed over the host network or written to the LAN cache.
	Supplemental func(context.Context) <-chan LANEvent

	UseCache bool      // emit cached entries and persist discoveries
	Prober   LANProber // nil = no probing (mDNS-only confirmation)
	Exclude  LANFilter // nil = nothing is excluded
	// A definitive local network permission denial is always reported and
	// waits for user action instead of restarting the backend.
	// Otherwise OnBackendError, when non-nil, is called at most once, with the platform
	// mDNS backend's last error, when the session never listened: the backend
	// was down as the session ended (every restart failed, or it was waiting
	// to retry) and no attempt had browsed for backendListenedAfter. A backend
	// that recovered on a retry (an mDNSResponder restart), or that browsed
	// for a while before failing late in the session, is not reported: the
	// scan did see the network. Without it, a browse that can never start —
	// mDNSResponder unreachable from a sandbox, Local Network permission
	// denied, no multicast socket — looks exactly like an empty network.
	// Called on the backend goroutine before the session's results are
	// complete (CollectLAN has not returned yet); it must not block.
	OnBackendError func(error)
}

// LANFilter keeps sightings a consumer never wants as device rows out of a
// session altogether. The CLI uses it for the VMs it runs itself: they belong
// in a Simulator list, not among LAN devices, yet a user-mode VM's mDNS
// announcement still escapes onto the host's LAN interface (SLIRP forwards
// guest multicast one way), so the engine has to know to drop it. An excluded
// identity is never emitted, probed or persisted, and one that was listed
// before the filter could tell is taken back with a LANRetracted event and
// deleted from the cache.
type LANFilter interface {
	// Exclude reports whether dev must not be listed. It runs on the engine
	// goroutine for every cached entry, live sighting and probe result, so it
	// has to be cheap.
	Exclude(dev models.LANDevice) bool
	// Changed delivers a value whenever Exclude's answer may have changed
	// for a device the session already listed (the CLI learns a VM's
	// hostname a moment after the session starts); the session then
	// re-checks everything it holds. May return nil, meaning never.
	Changed() <-chan struct{}
}

// Package seams. These are vars, not consts, so tests can swap the backend and
// the cache location and shrink the timings; production never reassigns them.
//
// A lanBackendFn implementation browses serviceType and calls emit for every
// resolved answer. It MUST return once ctx is done — the session waits for it
// before closing its event channel — and it may return a non-nil error at any
// time to have the session restart it (see runBackend).
var (
	lanBackendFn      = mdnsStreamBackend   // per-platform mDNS stream
	cacheLoadFn       = discoverycache.Load // recently-seen device cache
	offlineGrace      = 4 * time.Second     // cached & silent → Offline
	offlineRetryDelay = 30 * time.Second    // one re-probe after Offline
	probeWorkers      = 4                   // concurrent probes/resolves
	cacheFlushDelay   = time.Second         // debounce for cache writes
	backendRetryDelay = 2 * time.Second     // backend died mid-session
	backendRetries    = 3                   // ...restart attempts before giving up
	// backendListenedAfter is how long one backend attempt must browse before
	// it counts as having listened (see StreamOptions.OnBackendError). A
	// browse that can't start (sandbox, no Local Network permission, no
	// multicast socket) fails at once; one that ran this long saw the network.
	backendListenedAfter = time.Second
	// probeRetryInterval bounds how often a live device whose probe failed is
	// re-probed while it keeps announcing itself. The retry is driven by mDNS
	// re-sightings (a device mid-boot re-announces, and the hashicorp backend
	// re-sweeps every couple of seconds), never by a polling loop of our own,
	// so this only keeps a permanently-broken agent from being dialed on every
	// single sweep.
	probeRetryInterval = 5 * time.Second
	// cacheRefreshInterval is how often an unchanged, still-announcing device
	// re-stamps its cache entry's LastSeen. Repeat announcements otherwise
	// write nothing (see handleSighting), which is what keeps a long-lived
	// picker session from rewriting the cache file on every sweep; this bounds
	// how stale a still-present device's entry can get in such a session.
	cacheRefreshInterval = 5 * time.Minute
)

// streamEventBuffer decouples the engine loop from a consumer that renders
// between reads. Events are never dropped while the session is live; the loop
// simply blocks once the buffer fills.
const streamEventBuffer = 32

// newLANAnnotator returns a func applied to each live-sighted device before
// it is emitted, refining fields mDNS itself cannot supply (network interface
// display name, USB link speed). The default is a no-op; per-platform files
// override it in an init() — safe against init ordering because this default
// is a var initializer, which Go runs before any package's init() functions.
var newLANAnnotator = func(ctx context.Context) func(*models.LANDevice) {
	return func(*models.LANDevice) {}
}

// StreamLAN emits fresh cache entries immediately (when opts.UseCache), then
// live results and probe outcomes until ctx is cancelled. The channel closes
// when the session ends.
func StreamLAN(ctx context.Context, opts StreamOptions) <-chan LANEvent {
	out := make(chan LANEvent, streamEventBuffer)
	go func() {
		defer close(out)
		runLANStream(ctx, opts, out, false)
	}()
	return out
}

// collectSettle is how long CollectLAN waits after the most recent confirmed
// device event before concluding a batch scan has settled. It is a var, not
// a const, so tests can shrink it; production never reassigns it.
var collectSettle = 500 * time.Millisecond

// CollectLAN runs one LAN discovery session to completion and returns the
// confirmed devices it found — LANFound/LANUpdated only. A cache entry whose
// probe never confirms it (offline, unreachable) never leaks into the
// result. Devices merge by cache key; when a device is reported more than
// once (e.g. a probe superseding an mDNS-only sighting), the later event
// wins.
//
// The scan concludes as soon as it safely can: once at least one device has
// been confirmed, every known device's current probe has concluded, and
// collectSettle has passed with no further confirmation — or once timeout
// elapses, whichever comes first. Settle is deliberately gated on having
// confirmed *something*: arming it on an empty cache would conclude an empty
// scan long before mDNS has had a chance to answer.
func CollectLAN(ctx context.Context, opts StreamOptions, timeout time.Duration) ([]models.LANDevice, error) {
	return collectLAN(ctx, opts, timeout, true)
}

// CollectLANUntilTimeout collects confirmed LAN sightings for the entire
// bounded window, without settling when an unrelated device answers first.
// Name resolvers need this window to observe delayed conflicting name claims.
// Cache-only rows remain excluded, and retracted sightings are removed.
func CollectLANUntilTimeout(ctx context.Context, opts StreamOptions, timeout time.Duration) ([]models.LANDevice, error) {
	return collectLAN(ctx, opts, timeout, false)
}

func collectLAN(ctx context.Context, opts StreamOptions, timeout time.Duration, batch bool) ([]models.LANDevice, error) {
	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	out := make(chan LANEvent, streamEventBuffer)
	go func() {
		defer close(out)
		runLANStream(sessionCtx, opts, out, batch)
	}()

	devices := make(map[string]models.LANDevice)
	record := func(ev LANEvent) {
		// A superseded identity is the same device under a stale cache key.
		if ev.Supersedes != "" {
			delete(devices, ev.Supersedes)
		}
		key := discoverycache.Key(ev.Device.ID, ev.Device.DisplayName)
		switch ev.Kind {
		case LANRetracted:
			delete(devices, key)
		case LANFound, LANUpdated:
			devices[key] = ev.Device
		}
	}

	overall := time.NewTimer(timeout)
	defer overall.Stop()

	// conclude tears the session down and waits for it to fully finish before
	// collecting the result, so a caller never observes a session still
	// touching the cache or the seam vars it just used.
	conclude := func(err error) ([]models.LANDevice, error) {
		cancel()
		for ev := range out {
			record(ev)
		}
		if err == nil {
			err = ctx.Err()
		}
		result := make([]models.LANDevice, 0, len(devices))
		for _, dev := range devices {
			result = append(result, dev)
		}
		return result, err
	}

	for {
		select {
		case ev, ok := <-out:
			if !ok {
				return conclude(nil)
			}
			record(ev)
		case <-overall.C:
			return conclude(nil)
		case <-ctx.Done():
			return conclude(ctx.Err())
		}
	}
}

// lanDeviceState is the engine's bookkeeping for one device identity. It is
// owned exclusively by runLANStream's goroutine, so it carries no locks.
type lanDeviceState struct {
	dev models.LANDevice
	// advertised: the cables the latest sighting names (the cached record until
	// one arrives). One counts once heard this session, or while cached and not
	// found silent here; asked: those asked this session.
	advertised, heard, cached, asked, silent []string
	// fromCache: this identity entered the session as a LANCached row, so it
	// is the only kind that can go LANOffline.
	fromCache bool
	// sighted records a current mDNS identity, rather than a cached address
	// that still answers an agent version probe after enrollment changes its ID.
	sighted bool
	// confirmed: a live confirmation (mDNS sighting or probe success) has
	// been emitted for this identity.
	confirmed bool
	// probeConfirmed: a probe has succeeded at least once, so the device's
	// version fields are agent-verified rather than cache- or TXT-derived.
	probeConfirmed bool
	probing        bool
	// probeFailed: the most recent concluded probe failed.
	probeFailed bool
	// reportedFailure: consumers currently render this row as probe-failed, so
	// a repeat failure is not re-emitted. Cleared by any later confirmation
	// (a sighting-driven update or a successful probe), which is what makes a
	// device that comes back and fails again report the failure once more.
	reportedFailure bool
	// probeEnded is when the most recent probe concluded; it rate-limits the
	// re-sighting-driven retry (probeRetryInterval).
	probeEnded time.Time
	// persisted is when this identity was last written to the cache, bounding
	// the LastSeen refresh of an otherwise unchanged device.
	persisted time.Time
	// probeGen identifies the latest scheduled probe using a session-wide
	// generation. A mismatched result lost its target and is discarded.
	probeGen       int
	offline        bool
	retryScheduled bool
	// hint is the identity the latest sighting advertised; proven is the one
	// the latest successful probe's TLS handshake verified.
	hint, proven deviceIdentity
}

type deviceIdentity struct{ principal, tenant string }

func identityOf(dev models.LANDevice) deviceIdentity {
	return deviceIdentity{dev.PrincipalURI, dev.TenantUUID}
}

// setIdentity stamps the row's identity: the advertised one when the device
// advertises one, otherwise the one TLS proved if it names the row's own id.
func (st *lanDeviceState) setIdentity(dev *models.LANDevice) {
	id := st.hint
	if id.principal == "" && provesDeviceID(st.proven.principal, dev.ID) {
		id = st.proven
	}
	dev.PrincipalURI, dev.TenantUUID = id.principal, id.tenant
}

func provesDeviceID(principal, id string) bool {
	d, err := meshid.DeviceFromPrincipal(principal)
	return err == nil && d.UUID().String() == id
}

// cableAnswer is whether one advertised cable answered as its device.
type cableAnswer struct {
	key, addr string
	answered  bool
}

// onLinkFn and cableAnswersFn are seams for tests.
var (
	onLinkFn       = OnLink
	cableAnswersFn = CableAnswers
)

// lanProbeResult is one prober outcome handed back to the engine loop.
type lanProbeResult struct {
	key string
	gen int
	dev models.LANDevice
	err error
}

// lanStream holds one session's state. Every field is read and written on the
// runLANStream goroutine except the channels and the WaitGroup.
type lanStream struct {
	ctx  context.Context
	opts StreamOptions
	out  chan<- LANEvent

	states map[string]*lanDeviceState
	// instances is who announced through each DNS-SD service instance heard
	// this session; see supersedeInstanceOwner.
	instances map[lanInstance]*lanInstanceOwner
	cache     *discoverycache.Cache // nil when unavailable or not requested
	dirty     bool
	// Generations must remain unique when a state is removed and recreated
	// under the same key while its old probe is still running.
	nextProbeGen int
	// annotator builds the platform refinement applied to live sightings. It
	// is lazy (sync.OnceValue) because building it shells out on some
	// platforms — networksetup on darwin, Get-NetAdapter on windows, 0.5–2s —
	// and cached rows must reach the consumer before any of that happens.
	// Built on the engine goroutine, on the first live sighting, so the
	// session's single-goroutine ownership of its state still holds.
	annotator func() func(*models.LANDevice)

	emissions chan MDNSService
	results   chan lanProbeResult
	cables    chan cableAnswer
	retries   chan string
	sem       chan struct{}
	wg        sync.WaitGroup
	timers    []*time.Timer

	graceElapsed bool

	// Batch scans settle only while a confirmed row exists and no current
	// probe is pending. The engine owns both the timer and probe state, so
	// a new sighting can suspend settling before its probe is scheduled.
	batch       bool
	settleTimer *time.Timer
	settleC     <-chan time.Time
}

// runLANStream drives one session, ending after a quiet period in batch mode.
func runLANEngine(ctx context.Context, opts StreamOptions, out chan<- LANEvent, batch bool) {
	ctx, cancel := context.WithCancel(ctx)
	s := &lanStream{
		ctx:       ctx,
		opts:      opts,
		out:       out,
		states:    make(map[string]*lanDeviceState),
		instances: make(map[lanInstance]*lanInstanceOwner),
		emissions: make(chan MDNSService),
		results:   make(chan lanProbeResult),
		cables:    make(chan cableAnswer),
		retries:   make(chan string, 1),
		sem:       make(chan struct{}, probeWorkers),
		batch:     batch,
		annotator: sync.OnceValue(func() func(*models.LANDevice) { return newLANAnnotator(ctx) }),
	}
	defer func() {
		cancel() // Settling must also stop the backend before finish waits.
		s.finish()
	}()

	if opts.UseCache {
		s.emitCached()
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.runBackend()
	}()

	grace := time.NewTimer(offlineGrace)
	defer grace.Stop()

	// The flush ticker exists only when the session persists what it learns.
	var flushC <-chan time.Time
	if opts.UseCache {
		flush := time.NewTicker(cacheFlushDelay)
		defer flush.Stop()
		flushC = flush.C
	}
	// Nil with no filter, or a filter that never changes its mind; a nil
	// channel simply never fires.
	var changedC <-chan struct{}
	if opts.Exclude != nil {
		changedC = opts.Exclude.Changed()
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.settleC:
			return
		case svc := <-s.emissions:
			s.handleSighting(svc)
		case res := <-s.results:
			s.handleProbeResult(res)
		case a := <-s.cables:
			s.handleCableAnswer(a)
		case <-grace.C:
			s.handleGrace()
		case key := <-s.retries:
			s.handleRetry(key)
		case <-flushC:
			s.flush()
		case <-changedC:
			s.retractExcluded()
		}
		s.updateSettle()
	}
}

// excluded asks the consumer's filter, when there is one, whether dev must
// stay out of the session.
func (s *lanStream) excluded(dev models.LANDevice) bool {
	return s.opts.Exclude != nil && s.opts.Exclude.Exclude(dev)
}

// retract takes back a listed identity the filter now rejects: its row, its
// cache entry and its place in the settle gate all go. Every identity in
// states has been emitted at least once, so the consumer always has a row to
// drop.
func (s *lanStream) retract(key string) {
	st, known := s.states[key]
	if !known {
		return
	}
	delete(s.states, key)
	if s.cache != nil {
		s.cache.Delete(key)
		s.dirty = true
	}
	// A probe still in flight lost its target: its result arrives under a key
	// nobody holds and handleProbeResult discards it. The deleted state also
	// stops gating settle, even if that probe is still running.
	s.emit(LANEvent{Kind: LANRetracted, Device: st.dev})
}

// retractExcluded re-checks every listed identity after the filter reported a
// change of mind. Deleting from a map mid-range is safe in Go.
func (s *lanStream) retractExcluded() {
	for key, st := range s.states {
		if s.excluded(st.dev) {
			s.retract(key)
		}
	}
}

// finish tears the session down: pending retry timers are stopped, in-flight
// probes are awaited (they all abort on ctx, and waiting keeps the seam vars
// stable for the next session), and anything learned is persisted once.
func (s *lanStream) finish() {
	s.stopSettle()
	for _, t := range s.timers {
		t.Stop()
	}
	s.wg.Wait()
	s.flush()
}

// emitCached loads the device cache and replays every fresh entry, scheduling
// each one's verification probe. A cache that cannot be loaded is treated as
// an empty one: the cache is an accelerator and must never fail a scan.
func (s *lanStream) emitCached() {
	cache, err := cacheLoadFn()
	if err != nil || cache == nil {
		return
	}
	s.cache = cache

	now := time.Now()
	for _, entry := range cache.Fresh(now) {
		key := discoverycache.Key(entry.ID, entry.DisplayName)
		// An identity-less entry (written by a build that emitted hostname-less
		// sightings) is un-dialable and collapses every such device onto the
		// same key. Skip it; the next save drops it.
		if key == "" {
			continue
		}
		if _, dup := s.states[key]; dup {
			continue
		}
		if s.excluded(entry.Device()) {
			// A leftover from before the consumer knew to exclude it (a VM
			// cached by an older build). Forgotten now, or it would re-seed
			// every session for the rest of its TTL.
			s.cache.Delete(key)
			s.dirty = true
			continue
		}
		st := &lanDeviceState{dev: entry.Device(), advertised: entry.WiredAddresses, cached: entry.WiredAddresses, fromCache: true, persisted: entry.LastSeen}
		s.states[key] = st
		s.emit(LANEvent{Kind: LANCached, Device: st.dev})
		if s.opts.Prober != nil {
			s.scheduleProbe(key, st)
		}
	}
}

// runBackend keeps the platform mDNS stream alive for the session. A non-nil
// error while ctx is still live (mDNSResponder restart, D-Bus disconnect) is
// retried with a fixed delay; after the last attempt the session keeps
// serving probe and timer events with whatever it already knows.
func (s *lanStream) runBackend() {
	emit := func(svc MDNSService) {
		select {
		case s.emissions <- svc:
		case <-s.ctx.Done():
		}
	}
	listened := false // some attempt browsed for backendListenedAfter
	for attempt := 0; ; attempt++ {
		start := time.Now()
		err := lanBackendFn(s.ctx, wendyServiceType, emit)
		if err == nil || s.ctx.Err() != nil {
			return // browsed until the session ended (or stopped cleanly)
		}
		if errors.Is(err, ErrLocalNetworkDenied) {
			// Time spent waiting for a privacy decision is not time spent listening.
			s.reportNeverListened(false, err)
			return
		}
		if time.Since(start) >= backendListenedAfter {
			listened = true
		}
		if attempt >= backendRetries {
			log.Printf("discovery: LAN stream backend stopped: %v", err)
			s.reportNeverListened(listened, err)
			return
		}
		select {
		case <-time.After(backendRetryDelay):
		case <-s.ctx.Done():
			// The session ended with the backend down, waiting to retry.
			s.reportNeverListened(listened, err)
			return
		}
	}
}

// reportNeverListened tells the consumer, if it asked, that the session is
// ending without the mDNS backend ever having browsed — unless it did
// (listened). See StreamOptions.OnBackendError.
func (s *lanStream) reportNeverListened(listened bool, err error) {
	if !listened && s.opts.OnBackendError != nil {
		s.opts.OnBackendError(err)
	}
}

// handleSighting folds one live mDNS answer into the session.
func (s *lanStream) handleSighting(svc MDNSService) {
	dev := lanDeviceFromService(svc)
	key := discoverycache.Key(dev.ID, dev.DisplayName)
	if key == "" {
		// Neither a TXT device id, a display name, nor a hostname: there is no
		// identity to key a row (or a cache entry) by, and every such sighting
		// would collapse onto the same empty key as a nameless, un-dialable
		// row. Drop it rather than emit or persist it.
		return
	}
	if s.excluded(dev) {
		// Never a row: not listed, not probed, not persisted. Checked before
		// the annotator, whose first use may shell out. If this identity was
		// listed earlier (the filter has learned something since), that row
		// goes too.
		s.retract(key)
		// A prior connect or no-ID advertisement may have listed this same
		// host under a hostname-derived key. Retire that row too, without
		// migrating it onto the excluded identity or probing it again.
		if host := dev.HostKey(); host != "" && !hostDerivedIdentity(dev) {
			for oldKey, st := range s.states {
				if hostDerivedIdentity(st.dev) && st.dev.HostKey() == host {
					s.retract(oldKey)
				}
			}
		}
		return
	}
	s.annotate(&dev)
	now := time.Now()

	s.retireCachedHostAliases(key, dev)
	superseded := s.supersedeHostDerived(key, dev)
	if left := s.supersedeInstanceOwner(key, svc); left != "" {
		if superseded != "" {
			s.retract(left) // an event names one superseded identity
		} else {
			delete(s.states, left)
			if s.cache != nil {
				s.cache.Delete(left)
				s.dirty = true
			}
			superseded = left
		}
	}
	advertised := dev.WiredAddresses

	st, known := s.states[key]
	if !known {
		st = &lanDeviceState{dev: dev, advertised: advertised, heard: unionAddresses(nil, dev.IPAddress), confirmed: true, sighted: true, hint: identityOf(dev)}
		st.dev.WiredAddresses = st.cables()
		s.states[key] = st
		s.persist(st, now)
		s.emit(LANEvent{Kind: LANFound, Device: st.dev, Supersedes: superseded})
		s.scheduleProbe(key, st)
		s.askCables(key, st)
		return
	}

	st.sighted = true
	prevAddrs := st.dev.Addresses
	updated := applySighting(st.dev, dev)
	if !st.probeFailed {
		// Multi-homed churn guard: while the address the session already holds
		// still looks good, a re-sighting may refine it but never downgrade it.
		// A failed probe drops the guard — a target nothing answers at has
		// nothing left to protect.
		updated = preferStableTarget(st.dev, updated)
	}
	targetMoved := probeTargetChanged(st.dev, updated)
	st.hint = identityOf(dev)
	st.setIdentity(&updated)
	changed := mdnsFieldsChanged(st.dev, updated)
	returning := !st.confirmed
	// preferStableTarget picks ONE primary IPAddress, but a multi-homed device
	// answers on several interfaces (WiFi, USB link-local, IPv6) and the CLI may
	// only be able to reach it on one of them. Union every sighted address so the
	// dial ladder can try them all instead of collapsing to the primary alone.
	// Address-only updates must reach CollectLAN and picker subscribers too:
	// otherwise they retain the earlier event without the reachable sibling.
	updated.Addresses = unionAddresses([]string{updated.IPAddress}, prevAddrs...)
	updated.Addresses = unionAddresses(updated.Addresses, dev.IPAddress)
	st.advertised = advertised
	st.heard = unionAddresses(st.heard, dev.IPAddress)
	updated.WiredAddresses = st.cables()
	changed = changed || !slices.Equal(prevAddrs, updated.Addresses) ||
		!slices.Equal(st.dev.WiredAddresses, updated.WiredAddresses)
	st.dev = updated
	if targetMoved {
		// Nothing has verified this address yet, so the row must stop claiming
		// probe-confirmed data until the retargeted probe below answers.
		st.probeConfirmed = false
		st.dev.ProbeFailure = nil
		updated.ProbeFailure = nil
	}

	switch {
	case returning:
		// A cached (or offlined) row just proved it is on the network.
		st.confirmed = true
		st.offline = false
		s.persist(st, now)
		s.emitConfirmation(LANEvent{Kind: LANFound, Device: updated, Probed: st.probeConfirmed, Supersedes: superseded}, st)
	case changed || superseded != "":
		s.persist(st, now)
		s.emitConfirmation(LANEvent{Kind: LANUpdated, Device: updated, Probed: st.probeConfirmed, Supersedes: superseded}, st)
	default:
		// An unchanged re-announcement: no event, and no cache write beyond
		// the occasional LastSeen refresh, so a long-lived session does not
		// flush the cache file on every sweep.
		if now.Sub(st.persisted) >= cacheRefreshInterval {
			s.persist(st, now)
		}
	}

	switch {
	case targetMoved || superseded != "":
		// Retarget: a probe aimed at the old address (or booked under the
		// superseded identity) can no longer speak for this device — whether
		// it is still in flight (its result is discarded by generation),
		// failed there, or succeeded there.
		s.scheduleProbe(key, st)
	case st.probing || !st.probeFailed:
		// Verified, or a verification is already under way.
	case returning || now.Sub(st.probeEnded) >= probeRetryInterval:
		// The device is announcing itself but its agent did not answer last
		// time (mid-boot, agent restarting). Re-probing off the re-sighting
		// keeps that recovery event-driven on every platform.
		s.scheduleProbe(key, st)
	}
	s.askCables(key, st)
}

// cables returns the advertised cables known to be the device's own.
func (st *lanDeviceState) cables() []string {
	var out []string
	for _, a := range st.advertised {
		if slices.Contains(st.heard, a) || (slices.Contains(st.cached, a) && !slices.Contains(st.silent, a)) {
			out = append(out, a)
		}
	}
	return out
}

// askCables asks each advertised cable on this host's links, once a session
// and all at once, whether it is this device's; see CableAnswers. Off-link
// addresses cannot be asked, and the CLI never puts them first anyway.
func (s *lanStream) askCables(key string, st *lanDeviceState) {
	host := st.dev.Hostname
	if host == "" {
		return
	}
	for _, a := range st.advertised {
		if slices.Contains(st.heard, a) || slices.Contains(st.asked, a) || !onLinkFn(a) {
			continue
		}
		st.asked = append(st.asked, a)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			answered := cableAnswersFn(s.ctx, a, host)
			select {
			case s.cables <- cableAnswer{key: key, addr: a, answered: answered}:
			case <-s.ctx.Done():
			}
		}()
	}
}

// handleCableAnswer records whether a cable answered as the device's own. An
// ask the session cut short proves nothing.
func (s *lanStream) handleCableAnswer(a cableAnswer) {
	st, known := s.states[a.key]
	if !known || s.ctx.Err() != nil {
		return
	}
	if a.answered {
		st.heard = unionAddresses(st.heard, a.addr)
	} else {
		st.silent = unionAddresses(st.silent, a.addr)
	}
	wired := st.cables()
	if slices.Equal(wired, st.dev.WiredAddresses) {
		return
	}
	st.dev.WiredAddresses = wired
	s.persist(st, time.Now())
	s.emit(LANEvent{Kind: LANUpdated, Device: st.dev, Probed: st.probeConfirmed, ProbeFailed: st.reportedFailure})
}

// retireCachedHostAliases removes old UUID inventory rows when the same hostname
// now advertises another UUID, such as the first-boot to certificate-ID migration.
// An agent version probe confirms an address, not the cached advertised ID, so it
// cannot keep that old ID alive indefinitely. Distinct IDs actually sighted this
// session remain distinct. This changes discovery inventory only; certificate
// verification and saved connection pins remain responsible for authentication.
func (s *lanStream) retireCachedHostAliases(key string, dev models.LANDevice) {
	host := dev.HostKey()
	if st := s.states[key]; st != nil && st.sighted {
		return // Cache entries are loaded once; repeated announcements need no rescan.
	}
	if host == "" || !canonicalDiscoveryUUID(dev.ID) {
		return
	}
	for oldKey, st := range s.states {
		// Enrollment can change both the boot UUID and hostname. A stale
		// cached record at the same IP and agent port is the same obsolete
		// inventory entry; a responding version probe does not prove its ID.
		sameEndpoint := dev.IPAddress != "" && dev.IPAddress == st.dev.IPAddress && dev.Port == st.dev.Port
		if oldKey != key && st.fromCache && !st.sighted &&
			(st.dev.HostKey() == host || sameEndpoint) && canonicalDiscoveryUUID(st.dev.ID) {
			s.retract(oldKey)
		}
	}
}

func canonicalDiscoveryUUID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed != uuid.Nil && parsed.String() == id
}

// supersedeHostDerived retires an already-known identity that the sighting
// under key has just proven to be the same physical device: a connect-minted
// cache row (cacheConnectSuccess mints ID == DisplayName == hostname when it
// finds no existing entry) that the device's real TXT device id now replaces.
// The old row's probe bookkeeping migrates onto the new key, its cache entry
// is deleted, and the returned old key travels on the next event so consumers
// keyed by cache identity drop the stale row. "" when nothing was superseded.
func (s *lanStream) supersedeHostDerived(key string, dev models.LANDevice) string {
	host := dev.HostKey()
	if host == "" || hostDerivedIdentity(dev) {
		return "" // nothing better than a hostname to supersede *with*
	}
	for oldKey, st := range s.states {
		if oldKey == key || !hostDerivedIdentity(st.dev) || st.dev.HostKey() != host {
			continue
		}
		delete(s.states, oldKey)
		if s.cache != nil {
			s.cache.Delete(oldKey)
			s.dirty = true
		}
		if _, exists := s.states[key]; !exists {
			// Any probe still in flight was booked under oldKey and can no
			// longer be delivered (handleProbeResult discards it), so this
			// state is no longer probing; handleSighting schedules a fresh
			// probe under the new key.
			st.probing = false
			s.states[key] = st
		}
		return oldKey
	}
	return ""
}

// lanInstance names one DNS-SD service instance as heard on one interface.
// mDNS lets one responder own an instance name on a link, so on that link the
// name stands for a single device.
type lanInstance struct{ iface, name string }

// lanInstanceOwner is what the session knows about one lanInstance.
type lanInstanceOwner struct {
	owner     string   // identity the instance last resolved to
	displaced []string // identities it resolved to before that
	contested bool     // a displaced identity announced through it again
}

// supersedeInstanceOwner returns the identity that the sighting svc, resolved
// to key, has shown to be this same device under an identity it no longer
// advertises, or "" when there is none. The caller retires that identity.
//
// The evidence is the service instance: the one svc came from announced another
// identity earlier in this session, on the same interface. That is what
// enrollment does. The agent rewrites the id TXT record to the certificate's
// device UUID while the instance keeps its name, so a session that already
// listed the boot id would otherwise show the device twice, forever: no
// backend reports a withdrawn announcement, and a live-confirmed identity
// never goes offline on its own.
//
// It deliberately concludes little:
//   - A hostname, display name or address in common proves nothing here, and a
//     sighting without an instance name or interface is not considered.
//   - The earlier identity goes only once no instance still announces it. A
//     device seen on two interfaces keeps it until both report the new one.
//   - If the earlier identity announces through the instance again, two devices
//     are using one name (a conflict mDNS has not settled, or a stale answer).
//     It is listed again as a new sighting, and that instance never supersedes
//     anything for the rest of the session.
func (s *lanStream) supersedeInstanceOwner(key string, svc MDNSService) string {
	if svc.InstanceName == "" || svc.InterfaceName == "" {
		return ""
	}
	at := lanInstance{iface: svc.InterfaceName, name: svc.InstanceName}
	inst := s.instances[at]
	if inst == nil {
		s.instances[at] = &lanInstanceOwner{owner: key}
		return ""
	}
	previous := inst.owner
	if previous == key {
		return ""
	}
	inst.owner = key
	if inst.contested {
		return ""
	}
	if slices.Contains(inst.displaced, key) {
		inst.contested = true
		return ""
	}
	inst.displaced = append(inst.displaced, previous)
	if _, listed := s.states[previous]; !listed {
		return ""
	}
	for _, other := range s.instances {
		if other.owner == previous {
			return "" // still announced by another instance or interface
		}
	}
	return previous
}

// hostDerivedIdentity reports whether dev's identity was minted from its
// hostname rather than read from a wendyosdevice/id TXT record — the shape a
// connect-success cache write leaves behind, and the shape a device that
// advertises no id TXT record resolves to.
func hostDerivedIdentity(dev models.LANDevice) bool {
	host := dev.HostKey()
	return host != "" && strings.EqualFold(dev.ID, host) && strings.EqualFold(dev.DisplayName, host)
}

// emitConfirmation emits an event that (re)states what a surface should render
// for a device, clearing the "already reported as probe-failed" latch so a
// probe that fails again after this is reported again.
func (s *lanStream) emitConfirmation(ev LANEvent, st *lanDeviceState) {
	st.reportedFailure = false
	s.emit(ev)
}

// annotate applies the platform refinement to a live sighting, building the
// annotator on first use (see lanStream.annotator).
func (s *lanStream) annotate(dev *models.LANDevice) {
	s.annotator()(dev)
}

// handleProbeResult folds one prober outcome into the session.
func (s *lanStream) handleProbeResult(res lanProbeResult) {
	st, known := s.states[res.key]
	if !known {
		// The identity was retracted or superseded. Its former probe no
		// longer gates settle, and cannot update any current row.
		return
	}
	if res.gen != st.probeGen {
		// Stale: the probe target moved and a fresh probe is already running.
		return
	}
	st.probing = false
	st.probeEnded = time.Now()

	if res.err != nil {
		st.probeFailed = true
		previousFailure := st.dev.ProbeFailure
		failureChanged := (previousFailure == nil) != (res.dev.ProbeFailure == nil)
		if previousFailure != nil && res.dev.ProbeFailure != nil {
			failureChanged = previousFailure.Code != res.dev.ProbeFailure.Code ||
				previousFailure.Message != res.dev.ProbeFailure.Message ||
				!slices.Equal(previousFailure.NextSteps, res.dev.ProbeFailure.NextSteps)
		}
		st.dev.ProbeFailure = res.dev.ProbeFailure
		st.probeConfirmed = false
		switch {
		case st.fromCache && !st.confirmed:
			// Cached and never seen live: the grace window owns this row.
			if s.graceElapsed {
				s.markOffline(res.key, st)
			}
		case st.confirmed && (!st.reportedFailure || failureChanged):
			// The device is on the network but its agent did not answer: say
			// so once, so a surface stops spinning on "verifying" and can show
			// the probe-failure hint. Identical failures stay silent until
			// something else re-confirms the row.
			st.reportedFailure = true
			s.emit(LANEvent{Kind: LANUpdated, Device: st.dev, ProbeFailed: true})
		}
		return
	}

	st.probeFailed = false
	st.probeConfirmed = true
	st.offline = false
	st.proven = identityOf(res.dev)
	st.dev = applyProbe(st.dev, res.dev)
	st.setIdentity(&st.dev)
	if s.excluded(st.dev) {
		// The probe is what revealed it -- an agent that reports a VM board
		// but advertises no devicetype record -- so the row shown on the
		// sighting is taken back here.
		s.retract(res.key)
		return
	}
	s.persist(st, time.Now())

	kind := LANUpdated
	if !st.confirmed {
		kind = LANFound
		st.confirmed = true
	}
	s.emitConfirmation(LANEvent{Kind: kind, Device: st.dev, Probed: true}, st)
	// A device confirmed from the cache may never be sighted this session.
	s.askCables(res.key, st)
}

// handleGrace runs once, offlineGrace after session start: every cached row
// that neither answered its probe nor showed up on the network is offline.
func (s *lanStream) handleGrace() {
	s.graceElapsed = true
	for key, st := range s.states {
		if st.fromCache && !st.confirmed && st.probeFailed {
			s.markOffline(key, st)
		}
	}
}

// markOffline reports a failed cache verification and arms its single re-probe.
func (s *lanStream) markOffline(key string, st *lanDeviceState) {
	if st.offline {
		return
	}
	st.offline = true
	s.emit(LANEvent{Kind: LANOffline, Device: st.dev})

	if st.retryScheduled || s.opts.Prober == nil {
		return
	}
	st.retryScheduled = true
	s.timers = append(s.timers, time.AfterFunc(offlineRetryDelay, func() {
		select {
		case s.retries <- key:
		case <-s.ctx.Done():
		}
	}))
}

// handleRetry runs the one post-offline re-probe (devices mid-boot).
func (s *lanStream) handleRetry(key string) {
	st, known := s.states[key]
	if !known || st.confirmed || st.probing {
		return
	}
	s.scheduleProbe(key, st)
}

// scheduleProbe verifies a device against its current address on the probe
// pool. The result is delivered to the engine loop, never applied here.
func (s *lanStream) scheduleProbe(key string, st *lanDeviceState) {
	prober := s.opts.Prober
	if prober == nil {
		return
	}
	s.nextProbeGen++
	st.probeGen = s.nextProbeGen
	st.probing = true
	gen, dev := st.probeGen, st.dev

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		select {
		case s.sem <- struct{}{}:
		case <-s.ctx.Done():
			return
		}
		defer func() { <-s.sem }()

		// Marked so the prober's dial path cannot fall back to another mDNS
		// browse, which would start a fresh discovery session and probe from
		// there — see WithinProbe.
		// The prober bounds its individual attempts. A fixed outer deadline
		// here used to cut off slow mTLS handshakes and later addresses or org
		// credentials before their own budgets elapsed. Session cancellation
		// (including CollectLAN's overall scan limit) still stops the work.
		probed, err := prober(WithinProbe(s.ctx), dev)

		select {
		case s.results <- lanProbeResult{key: key, gen: gen, dev: probed, err: err}:
		case <-s.ctx.Done():
		}
	}()
}

// updateSettle runs after each engine event, using the current probe state
// (including queued probes and retargets) rather than a one-shot cache gate.
func (s *lanStream) updateSettle() {
	if !s.batch {
		return
	}
	confirmed := false
	for _, st := range s.states {
		if st.probing {
			s.stopSettle()
			return
		}
		confirmed = confirmed || st.confirmed
	}
	if !confirmed {
		s.stopSettle()
		return
	}
	if s.settleC == nil {
		if s.settleTimer == nil {
			s.settleTimer = time.NewTimer(collectSettle)
		} else {
			s.settleTimer.Reset(collectSettle)
		}
		s.settleC = s.settleTimer.C
	}
}

func (s *lanStream) stopSettle() {
	if s.settleTimer != nil {
		s.settleTimer.Stop()
	}
	s.settleC = nil
}

// emit hands one event to the consumer, abandoning it if the session is over.
func (s *lanStream) emit(ev LANEvent) {
	if ev.Kind == LANFound || ev.Kind == LANUpdated {
		s.stopSettle() // A confirmation restarts the quiet period.
	}
	select {
	case s.out <- ev:
	case <-s.ctx.Done():
	}
}

// persist records a device in the cache; the write itself is debounced by the
// flush ticker. A session without a cache keeps everything in memory.
//
// Replace, not Upsert: dev is the session's complete current view of the
// device (a live sighting's fields plus whatever a probe confirmed), so
// Upsert's non-zero-wins merge would only ever resurrect a value the device
// has since dropped — an mTLS flag or an orgid TXT record that went away.
func (s *lanStream) persist(st *lanDeviceState, now time.Time) {
	if s.cache == nil {
		return
	}
	st.persisted = now
	s.cache.Replace(discoverycache.EntryFromDevice(st.dev), now)
	s.dirty = true
}

// flush persists what the session has learned, at most once per
// cacheFlushDelay plus once at session end.
func (s *lanStream) flush() {
	if s.cache == nil || !s.dirty {
		return
	}
	// Cleared up front: a failing write must not retry on every tick.
	s.dirty = false
	if err := s.cache.Flush(time.Now()); err != nil {
		log.Printf("discovery: persisting device cache: %v", err)
	}
}

// applySighting folds a live mDNS answer into what the session already knows.
// The answer is authoritative for everything mDNS carries — identity, address,
// and TXT-derived metadata — so a record the device stopped advertising (tls,
// orgid, name) is actually cleared rather than kept alive by a stale value.
// Only the fields no mDNS answer can speak for, the ones an agent probe fills
// in, survive from the previous view: a re-announcement must not blank a
// probed agent version until the next probe replaces it. The principal is
// then reconciled with any probe proof by lanDeviceState.setIdentity.
func applySighting(stored, sighted models.LANDevice) models.LANDevice {
	dev := sighted
	dev.ProbeFailure = stored.ProbeFailure
	dev.AgentVersion = stored.AgentVersion
	// The advertisement's device type fills in only what nothing better has
	// supplied: a probe-verified (or earlier-cached) type is never downgraded
	// by a later announcement.
	if stored.DeviceType != "" {
		dev.DeviceType = stored.DeviceType
	}
	dev.OS = stored.OS
	dev.OSVersion = stored.OSVersion
	dev.CPUArchitecture = stored.CPUArchitecture
	return dev
}

// applyProbe folds an agent probe's answer into what the session already knows.
// The probe owns the version fields it read from the agent and the mTLS mode it
// actually negotiated (per the LANProber contract, that beats the tls TXT
// record); the address and mDNS metadata stay as the last sighting left them.
func applyProbe(stored, probed models.LANDevice) models.LANDevice {
	dev := stored
	dev.ProbeFailure = nil
	dev.IsMTLS = probed.IsMTLS
	dev.AgentVersion = probed.AgentVersion
	dev.DeviceType = probed.DeviceType
	dev.OS = probed.OS
	dev.OSVersion = probed.OSVersion
	dev.CPUArchitecture = probed.CPUArchitecture
	return dev
}

// preferStableTarget keeps the dial target and interface the session already
// holds whenever a re-sighting would only make them worse. Every hashicorp
// platform re-announces each device once per interface per sweep (and Windows
// adds an interface-less default sweep on top), so without this a multi-homed
// device oscillates: NetworkInterface flips to "" and back, the probe target
// swings between a USB-C gadget link and Wi-Fi, and each swing clears
// probeConfirmed — an endless OK↔spinner flicker plus a cache write per sweep.
//
// Only downgrades are refused, so a device that genuinely moves still
// retargets (an equally-good address always wins): the preferences are the
// ones the pre-stream batch path applied when it collapsed per-interface
// duplicates — a USB gadget link over anything else, IPv4 over IPv6,
// routable over link-local, and a known value over a blank one.
func preferStableTarget(stored, sighted models.LANDevice) models.LANDevice {
	dev := sighted
	if (stored.USB != "" && sighted.USB == "") || addressDowngrade(stored.IPAddress, sighted.IPAddress) {
		dev.IPAddress, dev.Hostname, dev.Port = stored.IPAddress, stored.Hostname, stored.Port
		dev.NetworkInterface, dev.USB = stored.NetworkInterface, stored.USB
		return dev
	}
	if dev.Hostname == "" {
		dev.Hostname = stored.Hostname
	}
	if dev.Port == 0 {
		dev.Port = stored.Port
	}
	if dev.NetworkInterface == "" {
		dev.NetworkInterface, dev.USB = stored.NetworkInterface, stored.USB
	}
	return dev
}

// addressDowngrade reports whether candidate is a strictly worse dial target
// than the stored address: blank where one was known, IPv6 for a device
// already answering on IPv4 (an IPv6 set typically leads with an RFC 4941
// temporary address that rotates away), or link-local where a routable
// address was known.
func addressDowngrade(stored, candidate string) bool {
	if stored == "" {
		return false
	}
	if candidate == "" {
		return true
	}
	if isIPv4LANAddress(stored) && !isIPv4LANAddress(candidate) {
		return true
	}
	return isRoutableLANAddress(stored) && !isRoutableLANAddress(candidate)
}

// isIPv4LANAddress reports whether addr (optionally "%zone"-suffixed) is an
// IPv4 or IPv4-mapped address.
func isIPv4LANAddress(addr string) bool {
	a, err := netip.ParseAddr(stripZone(addr))
	return err == nil && (a.Is4() || a.Is4In6())
}

// isRoutableLANAddress reports whether addr is a directly dialable address —
// all IPv4 (including 169.254.0.0/16 link-local) or non-link-local IPv6 — as
// opposed to an IPv6 link-local unicast address (fe80::/10), which needs a
// zone id and is a poor default dial target. An empty or unparseable address
// is treated as non-routable.
func isRoutableLANAddress(addr string) bool {
	a, err := netip.ParseAddr(stripZone(addr))
	if err != nil {
		return false
	}
	return a.Is4() || a.Is4In6() || !a.IsLinkLocalUnicast()
}

func stripZone(addr string) string {
	if i := strings.IndexByte(addr, '%'); i >= 0 {
		return addr[:i]
	}
	return addr
}

// unionAddresses returns existing with each addr appended if not already
// present, dropping blanks and preserving first-seen order. It accumulates every
// interface a device answers on across sightings so the dial ladder can try them
// all; callers put the primary address first.
func unionAddresses(existing []string, addrs ...string) []string {
	out := make([]string, 0, len(existing)+len(addrs))
	seen := make(map[string]bool, len(existing)+len(addrs))
	add := func(a string) {
		if a == "" || seen[a] {
			return
		}
		seen[a] = true
		out = append(out, a)
	}
	for _, a := range existing {
		add(a)
	}
	for _, a := range addrs {
		add(a)
	}
	return out
}

// mdnsFieldsChanged reports whether anything a live sighting carries (address
// or TXT-derived metadata) differs between two views of the same device.
func mdnsFieldsChanged(old, updated models.LANDevice) bool {
	return probeTargetChanged(old, updated) ||
		old.DisplayName != updated.DisplayName ||
		old.IsMTLS != updated.IsMTLS ||
		old.AssetID != updated.AssetID ||
		old.OrgID != updated.OrgID ||
		old.MeshName != updated.MeshName ||
		old.CloudName != updated.CloudName ||
		old.DeviceType != updated.DeviceType ||
		old.NetworkInterface != updated.NetworkInterface
}

// probeTargetChanged reports whether a probe would now dial somewhere else.
func probeTargetChanged(old, updated models.LANDevice) bool {
	return old.IPAddress != updated.IPAddress ||
		old.Port != updated.Port ||
		old.Hostname != updated.Hostname
}

func runLANStream(ctx context.Context, opts StreamOptions, out chan<- LANEvent, batch bool) {
	if opts.Supplemental == nil {
		runLANEngine(ctx, opts, out, batch)
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	extra := opts.Supplemental(ctx)
	primary := make(chan LANEvent)
	drain := primary
	drainExtra := extra
	done := make(chan struct{})
	go func() { defer close(done); defer close(drain); runLANEngine(ctx, opts, drain, batch) }()
	defer func() {
		cancel()
		for range drain {
		}
		<-done
		if drainExtra != nil {
			for range drainExtra {
			}
		}
	}()
	merged := supplementalRows{primary: map[string]LANEvent{}, extra: map[string]LANEvent{}}
	for primary != nil || extra != nil {
		fromExtra := false
		var event LANEvent
		var ok bool
		select {
		case <-ctx.Done():
			return
		case event, ok = <-primary:
			if !ok {
				primary = nil
				continue
			}
		case event, ok = <-extra:
			fromExtra = true
			if !ok {
				extra = nil
				continue
			}
		}
		event, ok = merged.accept(event, fromExtra)
		if !ok {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case out <- event:
		}
	}
}

// Keep both sources so a LAN update cannot overwrite a live authenticated mesh
// selector, and removing either source cannot erase the other's live result.
type supplementalRows struct{ primary, extra map[string]LANEvent }

func (s *supplementalRows) accept(event LANEvent, extra bool) (LANEvent, bool) {
	key := discoverycache.Key(event.Device.ID, event.Device.DisplayName)
	source := s.primary
	if extra {
		source = s.extra
	}
	switch event.Kind {
	case LANFound, LANUpdated:
		if event.Supersedes != "" && event.Supersedes != key {
			delete(source, event.Supersedes)
		}
		source[key] = event
	case LANRetracted, LANOffline:
		delete(source, key)
	}
	if !extra {
		if mesh, ok := s.extra[key]; ok {
			// Keep the mesh selector, but still retire the LAN alias that the
			// primary engine has replaced with this enrolled identity.
			if event.Supersedes != "" && (event.Kind == LANFound || event.Kind == LANUpdated) {
				mesh.Kind = LANUpdated
				mesh.Supersedes = event.Supersedes
				return mesh, true
			}
			return LANEvent{}, false
		}
	}
	if extra && (event.Kind == LANRetracted || event.Kind == LANOffline) {
		if primary, ok := s.primary[key]; ok {
			primary.Kind = LANUpdated
			return primary, true
		}
	}
	return event, true
}
