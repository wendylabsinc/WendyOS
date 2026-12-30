package meshroles

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// Config binds one manager to one enrolled node for its lifetime. Probe must
// authenticate the exact peer over the local mesh and respect its deadline.
type Config struct {
	Self     meshid.Device
	Snapshot func() localmesh.NodeSnapshot
	Publish  func(context.Context, localmesh.RoleSet) error
	Probe    func(context.Context, meshid.Device, string, uint64) (ready, established bool, err error)
}

// Handler belongs to a trusted in-process role implementation. Start returns
// when ready and observes ctx for the entire acquisition. Stop runs once,
// after cancellation and Start's return, including failed preparation. Neither
// runs in the router or under the manager lock. Accept is an optional pure,
// nonblocking filter on remote signed advertisements.
type Handler struct {
	Start  func(context.Context, uint64) error
	Stop   func(uint64)
	Accept func(localmesh.Manifest) bool
}

type Manager struct {
	cfg     Config
	wake    chan struct{}
	mu      sync.Mutex
	ctx     context.Context
	closed  bool
	regs    map[string]*Registration
	views   map[string]View
	missing map[string]time.Time
	watches map[chan View]subscription
	checks  map[claim]*recheck
	workers sync.WaitGroup
}

// Registration controls the eligibility of one worker. Old handles become
// inert on Close, even if a replacement worker uses the same role name.
type Registration struct {
	m                *Manager
	name             string
	handler          Handler
	eligible, closed bool
	retry            time.Time
	vacancy          vacancy
	work             *worker
	conflicts        map[meshid.Device]*conflict
}

func New(cfg Config) *Manager {
	return &Manager{cfg: cfg, wake: make(chan struct{}, 1), regs: make(map[string]*Registration),
		views: make(map[string]View), missing: make(map[string]time.Time), watches: make(map[chan View]subscription),
		checks: make(map[claim]*recheck)}
}

// Register begins offering an eligible worker. Pass an empty Handler when the
// worker operates entirely through Lookup and Confirm.
func (m *Manager) Register(role string, h Handler) (*Registration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !localmesh.ValidRole(role) || !m.cfg.Self.IsValid() || m.cfg.Self.IsOperator() || m.cfg.Snapshot == nil || m.cfg.Publish == nil || m.cfg.Probe == nil {
		return nil, errors.New("invalid mesh role or manager configuration")
	}
	if m.closed || len(m.regs) >= localmesh.MaxRoles || m.regs[role] != nil {
		return nil, errors.New("mesh role registration unavailable")
	}
	r := &Registration{m: m, name: role, handler: h, eligible: true, conflicts: make(map[meshid.Device]*conflict)}
	m.regs[role] = r
	m.Notify()
	return r, nil
}

func (r *Registration) SetEligible(eligible bool) {
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	if r.closed || r.eligible == eligible {
		return
	}
	r.eligible = eligible
	if !eligible {
		r.revoke()
	}
	r.m.Notify()
}

func (r *Registration) Close() {
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	r.revoke()
	if r.work == nil {
		delete(r.m.regs, r.name)
	}
	r.m.Notify()
}

// Fail immediately cancels a failing run and withdraws its offer for a
// cooldown. Late failures from superseded workers have no effect.
func (r *Registration) Fail(run uint64) {
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	if r.work != nil && r.work.run == run && r.work.ctx.Err() == nil {
		r.retry = time.Now().Add(retryDelay)
		r.revoke()
		r.m.Notify()
	}
}

func (r *Registration) revoke() {
	if r.work != nil {
		r.work.cancel()
	}
	r.vacancy = vacancy{}
	clear(r.conflicts)
}

// Notify coalesces route, directory and worker changes. Safe in a node actor.
func (m *Manager) Notify() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) Lookup(role string) View {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.views[role]
}

type subscription struct {
	role string
	stop func() bool
}

// Called under m.mu. A closed buffered channel would otherwise still deliver
// its last ready binding, even after the corresponding worker was stopped.
func (m *Manager) closeWatch(ch chan View) {
	delete(m.watches, ch)
	select {
	case <-ch:
	default:
	}
	close(ch)
}

// Watch delivers an initial view and the most recent transition until ctx or
// the manager ends. Backpressure replaces pending state with the latest view.
func (m *Manager) Watch(ctx context.Context, role string) <-chan View {
	ch := make(chan View, 1)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || !localmesh.ValidRole(role) || ctx.Err() != nil {
		close(ch)
		return ch
	}
	ch <- m.views[role]
	stop := context.AfterFunc(ctx, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if _, ok := m.watches[ch]; ok {
			m.closeWatch(ch)
		}
	})
	m.watches[ch] = subscription{role: role, stop: stop}
	return ch
}

type claim struct {
	role string
	peer meshid.Device
	run  uint64
}

type recheck struct {
	next              time.Time
	pending, disowned bool
}

// Suspect requests a bounded live check after failed use of a selected peer.
// A transport failure alone cannot revoke a healthy remote worker. Only
// explicit denial of the same run suppresses its cached advertisement.
func (m *Manager) Suspect(role string, peer meshid.Device, run uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := m.views[role]
	if m.closed || m.ctx == nil || m.cfg.Probe == nil || !v.Reachable || v.Holder != peer || v.Run != run || peer == m.cfg.Self {
		return
	}
	key := claim{role, peer, run}
	c := m.checks[key]
	if c != nil && (c.pending || c.disowned || time.Now().Before(c.next)) {
		return
	}
	c = &recheck{pending: true}
	m.checks[key] = c
	ctx, cancel := context.WithTimeout(m.ctx, probeTimeout)
	m.workers.Go(func() {
		defer cancel()
		ready, _, err := m.cfg.Probe(ctx, peer, role, run)
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.checks[key] != c {
			return
		}
		c.pending = false
		c.next = time.Now().Add(retryDelay)
		if err == nil && ctx.Err() == nil && !ready {
			c.disowned = true
			m.Notify()
		}
	})
}

// Holds revalidates an exact claim, including during a contested merge. It
// never grants the caller's application-level authorisation.
func (m *Manager) Holds(role string, peer meshid.Device, run uint64) bool {
	if run == 0 {
		return false
	}
	if peer == m.cfg.Self {
		ready, _ := m.Confirm(role, run)
		return ready
	}
	if m.cfg.Snapshot == nil {
		return false
	}
	// A reporter request can arrive between manifest admission and the next
	// election tick. Use the current proof and the same eligibility predicate.
	snapshot := m.cfg.Snapshot()
	current, ok := Reachable(snapshot, time.Now())[peer]
	if !ok || snapshot.Self != m.cfg.Self || current.Roles[role] != run {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	if c := m.checks[claim{role, peer, run}]; c != nil && c.disowned {
		return false
	}
	if r := m.regs[role]; r != nil {
		if r.handler.Accept != nil && !r.handler.Accept(current) {
			return false
		}
	}
	return true
}

// Confirm answers a peer's challenge for an exact local run. Never confirm
// a cancelled worker, a pending publication, or an expired self lease.
func (m *Manager) Confirm(role string, run uint64) (ready, established bool) {
	if run == 0 || m.cfg.Snapshot == nil {
		return false, false
	}
	snapshot := m.cfg.Snapshot()
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	r := m.regs[role]
	if m.closed || r == nil || r.work == nil || r.work.ctx.Err() != nil || r.work.run != run || !r.work.prepared || snapshot.Self != m.cfg.Self {
		return false, false
	}
	if Reachable(snapshot, now)[m.cfg.Self].Roles[role] != run {
		return false, false
	}
	return true, !r.work.ready.IsZero() && now.Sub(r.work.ready) >= establishedAfter
}
