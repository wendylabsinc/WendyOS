package meshroles

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"maps"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

const (
	discoveryDelay   = 3 * time.Second
	lossGrace        = 10 * time.Second
	slotSpacing      = 3 * time.Second
	mergeDelay       = 5 * time.Second
	establishedAfter = time.Minute
	prepareTimeout   = 15 * time.Second
	probeTimeout     = 5 * time.Second
	retryDelay       = 5 * time.Second
)

type worker struct {
	run             uint64
	ctx             context.Context
	cancel          context.CancelFunc
	deadline, ready time.Time
	prepared        bool
}
type conflict struct {
	run     uint64
	next    time.Time
	pending bool
	reply   *confirmation
}
type confirmation struct {
	established bool
	expires     time.Time
}

// Run owns all election decisions and manifest writes. Wakeups do not talk
// to peers; the local tick also catches proof deadlines and lost notifications.
func (m *Manager) Run(ctx context.Context) {
	m.mu.Lock()
	if m.ctx != nil {
		m.mu.Unlock()
		return
	}
	m.ctx = ctx
	m.mu.Unlock()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var submitted localmesh.RoleSet
	for ctx.Err() == nil {
		snapshot := m.cfg.Snapshot()
		now := time.Now()
		peers := Reachable(snapshot, now)
		if snapshot.Self != m.cfg.Self {
			clear(peers)
		}
		next := m.reconcile(ctx, now, peers)
		if !maps.Equal(submitted, next) {
			if err := m.cfg.Publish(ctx, maps.Clone(next)); err == nil {
				submitted = next
				m.Notify()
			} else {
				// Do not advertise readiness on a failed publication. Preserve other
				// healthy workers and retry the complete replacement on the next tick.
				m.mu.Lock()
				for name, run := range next {
					if run != 0 && submitted[name] != run {
						if r := m.regs[name]; r != nil && r.work != nil && r.work.run == run {
							r.retry = time.Now().Add(retryDelay)
							r.revoke()
						}
					}
				}
				m.mu.Unlock()
			}
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		case <-m.wake:
		}
	}
	m.mu.Lock()
	m.closed = true
	for _, r := range m.regs {
		r.closed = true
		r.revoke()
	}
	clear(m.views)
	clear(m.checks)
	for ch, sub := range m.watches {
		// The caller's context can outlive several mesh configurations.
		sub.stop()
		m.closeWatch(ch)
	}
	m.mu.Unlock()
	if len(submitted) != 0 {
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		_ = m.cfg.Publish(shutdown, nil)
		cancel()
	}
	m.workers.Wait()
}

func (m *Manager) reconcile(ctx context.Context, now time.Time, peers map[meshid.Device]localmesh.Manifest) localmesh.RoleSet {
	m.mu.Lock()
	defer m.mu.Unlock()
	self := m.cfg.Self
	local, valid := peers[self]
	for k := range m.checks {
		if peers[k.peer].Roles[k.role] != k.run {
			delete(m.checks, k)
		}
	}
	holders := make(map[string]map[meshid.Device]uint64)
	ahead := make(map[string]int)
	for d, manifest := range peers {
		if d == self {
			continue
		}
		for role, run := range manifest.Roles {
			if c := m.checks[claim{role, d, run}]; c != nil && c.disowned {
				continue
			}
			if r := m.regs[role]; r != nil {
				if r.handler.Accept != nil && !r.handler.Accept(manifest) {
					continue
				}
				if preferred(role, d, self) {
					ahead[role]++
				}
			}
			if run != 0 {
				if holders[role] == nil {
					holders[role] = make(map[meshid.Device]uint64)
				}
				holders[role][d] = run
			}
		}
	}
	next := make(localmesh.RoleSet)
	for name, r := range m.regs {
		if r.closed || !r.eligible || !valid || now.Before(r.retry) {
			r.revoke()
			continue
		}
		next[name] = 0
		remote := holders[name]
		if remote == nil {
			remote = make(map[meshid.Device]uint64)
			holders[name] = remote
		}
		r.step(ctx, now, local.Roles[name], remote, peers, ahead[name])
		if now.Before(r.retry) {
			delete(next, name)
			continue
		}
		if w := r.work; w != nil && w.ctx.Err() == nil && w.prepared {
			next[name] = w.run
			if !w.ready.IsZero() {
				remote[self] = w.run
			}
		}
	}
	views := make(map[string]View)
	for role, claims := range holders {
		if len(claims) > 0 {
			views[role] = resolve(role, m.views[role], claims, self)
			delete(m.missing, role)
		}
	}
	for role, old := range m.views {
		if views[role].Reachable {
			continue
		}
		_, stillPresent := peers[old.Holder]
		if !stillPresent && old.Holder != self {
			if m.missing[role].IsZero() {
				m.missing[role] = now
			}
			if now.Sub(m.missing[role]) < lossGrace {
				old.Reachable = false
				old.Contested = false
				views[role] = old
				continue
			}
		}
		delete(m.missing, role)
	}
	for ch, sub := range m.watches {
		name := sub.role
		if m.views[name] != views[name] {
			select {
			case <-ch:
			default:
			}
			ch <- views[name]
		}
	}
	m.views = views
	return next
}

func (r *Registration) step(ctx context.Context, now time.Time, advertised uint64, peers map[meshid.Device]uint64, live map[meshid.Device]localmesh.Manifest, ahead int) {
	// A cancelled worker still owns its slot until Stop returns.
	w := r.work
	if w != nil {
		if w.ctx.Err() != nil {
			return
		}
		if w.ready.IsZero() {
			if !now.Before(w.deadline) {
				r.retry = now.Add(retryDelay)
				r.revoke()
				return
			}
			if w.prepared && advertised == w.run {
				w.ready = now
			} else {
				if len(peers) > 0 {
					r.revoke()
				}
				return
			}
		}
		if advertised != w.run {
			r.revoke()
			return
		}
		r.merge(now, peers)
		return
	}
	if len(peers) > 0 {
		r.vacancy = vacancy{}
		return
	}
	delay := discoveryDelay
	last := r.m.views[r.name]
	if _, present := live[last.Holder]; last.Run != 0 && !present && last.Holder != r.m.cfg.Self {
		delay = lossGrace
	}
	if !r.vacancy.ready(now, delay, slotSpacing, ahead) {
		return
	}
	r.vacancy = vacancy{}
	var raw [8]byte
	rand.Read(raw[:])
	life, cancel := context.WithCancel(ctx)
	w = &worker{ctx: life, cancel: cancel, run: max(1, binary.BigEndian.Uint64(raw[:])), deadline: now.Add(prepareTimeout)}
	r.work = w
	r.m.workers.Go(func() {
		var err error
		if r.handler.Start != nil {
			err = r.handler.Start(life, w.run)
		}
		r.m.mu.Lock()
		if life.Err() == nil {
			if err != nil {
				r.retry = time.Now().Add(retryDelay)
				r.revoke()
			} else {
				w.prepared = true
			}
		}
		r.m.mu.Unlock()
		r.m.Notify()
		<-life.Done()
		if r.handler.Stop != nil {
			r.handler.Stop(w.run)
		}
		r.m.mu.Lock()
		r.work = nil
		if r.closed {
			delete(r.m.regs, r.name)
		}
		r.m.mu.Unlock()
		r.m.Notify()
	})
}

// Each conflict is keyed by peer and run. Disappearing routes, withdrawal
// and replacement invalidate any outstanding confirmation.
func (r *Registration) merge(now time.Time, peers map[meshid.Device]uint64) {
	for d, c := range r.conflicts {
		if peers[d] != c.run {
			delete(r.conflicts, d)
		}
	}
	mature := now.Sub(r.work.ready) >= establishedAfter
	var candidate meshid.Device
	probing := false
	for d, run := range peers {
		c := r.conflicts[d]
		if c == nil {
			c = &conflict{run: run, next: now.Add(mergeDelay)}
			r.conflicts[d] = c
		}
		if a := c.reply; a != nil {
			c.reply = nil
			if now.Before(a.expires) && ((a.established && !mature) ||
				(a.established == mature && preferred(r.name, d, r.m.cfg.Self))) {
				r.revoke()
				return
			}
		}
		if c.pending {
			probing = true
			continue
		}
		if now.Before(c.next) || (mature && !preferred(r.name, d, r.m.cfg.Self)) {
			continue
		}
		if !candidate.IsValid() || c.next.Before(r.conflicts[candidate].next) ||
			(c.next.Equal(r.conflicts[candidate].next) && preferred(r.name, d, candidate)) {
			candidate = d
		}
	}
	if probing || !candidate.IsValid() {
		return
	}
	c := r.conflicts[candidate]
	c.pending = true
	ctx, cancel := context.WithTimeout(r.work.ctx, probeTimeout)
	r.m.workers.Go(func() {
		defer cancel()
		ready, established, err := r.m.cfg.Probe(ctx, candidate, r.name, c.run)
		r.m.mu.Lock()
		defer r.m.mu.Unlock()
		if r.conflicts[candidate] != c {
			return
		}
		c.pending = false
		c.next = time.Now().Add(retryDelay)
		if err == nil && ctx.Err() == nil {
			if ready {
				c.reply = &confirmation{established, time.Now().Add(probeTimeout)}
			} else {
				// Denial belongs to the advertised claim. It must survive our
				// own worker stopping, just like denial after a failed use.
				r.m.checks[claim{r.name, candidate, c.run}] = &recheck{disowned: true}
			}
			r.m.Notify()
		}
	})
}
