package robotinteraction

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/world/production/robotspatial"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
)

type interaction struct {
	state         State
	revision      uint64
	acceptedAt    time.Time
	ready         map[string]VerifiedEvidence
	acquisition   *VerifiedEvidence
	lastHelper    *robotspatial.Position
	evidenceCount int
}

type Manager struct {
	mu           sync.Mutex
	config       Config
	robots       map[string]RobotCapabilities
	tasks        map[string]*interaction
	usedEvidence map[EvidenceRef]bool
	clock        *robotspatial.Clock
	stopped      bool
}

func New(c Config) (*Manager, error) {
	if !bounded(c.Generation) || c.ExpiresAt.IsZero() || len(c.Robots) < 2 || len(c.Robots) > 128 || c.Positions == nil || c.Clock == nil {
		return nil, ErrRefused
	}
	if c.MaxRequests == 0 {
		c.MaxRequests = 128
	}
	if c.MaxRequests < 1 || c.MaxRequests > 4096 {
		return nil, ErrRefused
	}
	m := &Manager{config: c, robots: map[string]RobotCapabilities{}, tasks: map[string]*interaction{}, usedEvidence: map[EvidenceRef]bool{}}
	for _, r := range c.Robots {
		if !bounded(r.RobotID) || !positive(r.BodyRadiusM, 10) || len(r.HelpSkills) > 32 {
			return nil, ErrRefused
		}
		if _, ok := m.robots[r.RobotID]; ok {
			return nil, ErrRefused
		}
		if r.Gripper {
			if !positive(r.MaxPayloadKG, 1000) || !positive(r.ReachM, 10) {
				return nil, ErrRefused
			}
		} else if r.MaxPayloadKG != 0 || r.ReachM != 0 {
			return nil, ErrRefused
		}
		for i, s := range r.HelpSkills {
			if !bounded(s) || slices.Contains(r.HelpSkills[:i], s) {
				return nil, ErrRefused
			}
		}
		r.HelpSkills = slices.Clone(r.HelpSkills)
		m.robots[r.RobotID] = r
	}
	return m, nil
}

func (m *Manager) readClock(ctx context.Context) (robotspatial.Clock, error) {
	if err := ctx.Err(); err != nil {
		return robotspatial.Clock{}, err
	}
	c, e := m.config.Clock(ctx)
	if e != nil {
		return c, e
	}
	if c.SampleTime.IsZero() || !bounded(c.SampleClockDomain) || !bounded(c.ServerBootID) || c.DeploymentGeneration == 0 || c.PhysicalEarliest.IsZero() || c.PhysicalLatest.Before(c.PhysicalEarliest) || c.PhysicalLatest.Sub(c.PhysicalEarliest) > time.Second {
		return c, ErrUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return c, ErrStopped
	}
	if m.clock != nil && !sameClock(*m.clock, c) {
		m.stopLocked("World clock generation changed")
		return c, ErrStopped
	}
	if m.clock != nil && (c.SampleTime.Before(m.clock.SampleTime) || c.PhysicalLatest.Before(m.clock.PhysicalLatest)) {
		return c, ErrUnavailable
	}
	copy := c
	m.clock = &copy
	return c, ctx.Err()
}

func sameClock(a, b robotspatial.Clock) bool {
	return a.SampleClockDomain == b.SampleClockDomain && a.ServerBootID == b.ServerBootID && a.DeploymentGeneration == b.DeploymentGeneration
}

// Offer must receive an actor ID from the authenticated A2A session, not from
// the request body. Identical retries retain the original deadline and state.
func (m *Manager) Offer(ctx context.Context, actor string, r Request) (State, error) {
	if r.Validate() != nil || actor != r.FromID || r.Generation != m.config.Generation {
		return State{}, ErrRefused
	}
	c, e := m.readClock(ctx)
	if e != nil {
		return State{}, e
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return State{}, ErrStopped
	}
	if existing, ok := m.tasks[r.ID]; ok {
		if existing.state.Request != r {
			return State{}, ErrConflict
		}
		m.expireLocked(existing, c)
		return clone(existing.state), nil
	}
	if len(m.tasks) >= m.config.MaxRequests || time.Unix(0, r.IssuedUnixNS).After(c.PhysicalEarliest) || !c.PhysicalLatest.Before(time.Unix(0, r.ExpiresUnixNS)) || time.Unix(0, r.ExpiresUnixNS).After(m.config.ExpiresAt) {
		return State{}, ErrRefused
	}
	from, fok := m.robots[r.FromID]
	to, tok := m.robots[r.ToID]
	if !fok || !tok {
		return State{}, ErrRefused
	}
	t := &interaction{state: State{Request: r, Phase: Offered}, ready: map[string]VerifiedEvidence{}}
	switch {
	case !to.Navigate:
		t.state.Phase = Rejected
		t.state.Reason = "helper navigation capability missing"
	case r.Kind == Handoff && (!from.Gripper || !to.Gripper):
		t.state.Phase = Rejected
		t.state.Reason = "gripper capability missing"
	case r.Kind == Handoff && (r.ObjectMassKG > from.MaxPayloadKG || r.ObjectMassKG > to.MaxPayloadKG):
		t.state.Phase = Rejected
		t.state.Reason = "object exceeds commissioned payload capacity"
	case r.Kind == Help && !slices.Contains(to.HelpSkills, r.HelpSkill):
		t.state.Phase = Rejected
		t.state.Reason = "requested help capability missing"
	}
	m.tasks[r.ID] = t
	return clone(t.state), nil
}

func (m *Manager) Accept(ctx context.Context, actor, id string) (State, error) {
	c, e := m.readClock(ctx)
	if e != nil {
		return State{}, e
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, e := m.currentLocked(actor, id, c)
	if e != nil {
		return State{}, e
	}
	if actor != t.state.Request.ToID || t.state.Phase != Offered {
		return clone(t.state), ErrRefused
	}
	t.state.Phase = Accepted
	t.acceptedAt = c.PhysicalLatest
	t.revision++
	return clone(t.state), nil
}

func (m *Manager) Reject(ctx context.Context, actor, id, reason string) (State, error) {
	if !bounded(reason) {
		return State{}, ErrRefused
	}
	c, e := m.readClock(ctx)
	if e != nil {
		return State{}, e
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, e := m.currentLocked(actor, id, c)
	if e != nil {
		return State{}, e
	}
	if actor != t.state.Request.ToID || t.state.Phase != Offered {
		return clone(t.state), ErrRefused
	}
	t.state.Phase = Rejected
	t.state.Reason = reason
	t.revision++
	return clone(t.state), nil
}

// Plan reads new authoritative poses on every call. No caller-supplied target
// coordinates are accepted. It does not dispatch a navigation command.
func (m *Manager) Plan(ctx context.Context, actor, id string) (State, error) {
	s, rev, e := m.snapshot(ctx, actor, id)
	if e != nil {
		return State{}, e
	}
	if actor != s.Request.ToID || (s.Phase != Accepted && s.Phase != Approaching) {
		return s, ErrRefused
	}
	p, e := m.config.Positions.QueryPair(ctx, s.Request.FromID, s.Request.ToID)
	if e != nil {
		return s, e
	}
	c, e := m.readClock(ctx)
	if e != nil {
		return s, e
	}
	if e = m.validatePair(s.Request, p, c); e != nil {
		return s, e
	}
	goal, e := m.goal(s.Request, p)
	if e != nil {
		return s, e
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, e := m.commitLocked(actor, id, rev, c)
	if e != nil {
		return State{}, e
	}
	travel := t.state.ObservedTravelM
	if last := t.lastHelper; last != nil {
		if p.Helper.Observation.SampleTime().Before(last.Observation.SampleTime()) {
			return clone(t.state), ErrUnavailable
		}
		d := distance(p.Helper.Observation.PositionM, last.Observation.PositionM)
		if p.Helper.Observation.SampleTime().Equal(last.Observation.SampleTime()) && d > 1e-8 {
			return clone(t.state), ErrRefused
		}
		travel += d
	}
	remaining := s.Request.MaxTravelM - travel
	if remaining < 0 || distance(goal.PositionM[:], p.Helper.Observation.PositionM) > remaining {
		return clone(t.state), fmt.Errorf("%w: observed travel or approach exceeds budget", ErrRefused)
	}
	goal.RemainingTravelM = remaining
	t.state.Goal = &goal
	t.state.ObservedTravelM = travel
	t.state.Phase = Approaching
	copy := p.Helper
	copy.Observation.PositionM = slices.Clone(copy.Observation.PositionM)
	t.lastHelper = &copy
	t.revision++
	return clone(t.state), nil
}

func (m *Manager) goal(r Request, p robotspatial.Pair) (Goal, error) {
	from, to := m.robots[r.FromID], m.robots[r.ToID]
	// This is an uncertainty allowance, not a calibrated collision probability.
	padding := 3 * math.Sqrt(p.Relative.PositionCovariance[0]+p.Relative.PositionCovariance[4]+p.Relative.PositionCovariance[8])
	stand := math.Max(r.StandoffM, from.BodyRadiusM+to.BodyRadiusM+0.1+padding)
	if r.Kind == Handoff && stand+padding > from.ReachM+to.ReachM {
		return Goal{}, fmt.Errorf("%w: no reachable handoff with current uncertainty", ErrRefused)
	}
	d := distance(p.Requester.Observation.PositionM, p.Helper.Observation.PositionM)
	if d < 1e-6 {
		return Goal{}, fmt.Errorf("%w: coincident poses have no approach bearing", ErrUnavailable)
	}
	g := Goal{Frame: p.Requester.Observation.Frame, StandoffM: stand, UncertaintyPaddingM: padding, RequesterRecordSHA256: p.Requester.RecordSHA256, HelperRecordSHA256: p.Helper.RecordSHA256, SampleValidUntil: minimum(p.Requester.SampleValidUntil, p.Helper.SampleValidUntil), PhysicalValidUntil: minimum(time.Unix(0, r.ExpiresUnixNS), minimum(p.Requester.PhysicalValidUntil, p.Helper.PhysicalValidUntil))}
	for i := range g.PositionM {
		g.PositionM[i] = p.Requester.Observation.PositionM[i] + (p.Helper.Observation.PositionM[i]-p.Requester.Observation.PositionM[i])*stand/d
	}
	return g, nil
}

func (m *Manager) validatePair(r Request, p robotspatial.Pair, c robotspatial.Clock) error {
	if !sameClock(p.Clock, c) || p.Clock.SampleTime.After(c.SampleTime) || p.Clock.PhysicalLatest.After(c.PhysicalLatest) {
		return ErrUnavailable
	}
	a, b := p.Requester, p.Helper
	if a.RobotID != r.FromID || b.RobotID != r.ToID || a.Observation.RobotID != r.FromID || b.Observation.RobotID != r.ToID || a.Observation.Validate() != nil || b.Observation.Validate() != nil || a.Observation.Kind != "pose" || b.Observation.Kind != "pose" || a.Observation.Frame != b.Observation.Frame || a.Observation.RunID != b.Observation.RunID || a.Observation.SimulationEpoch != b.Observation.SimulationEpoch || a.Observation.SimulationAnchorUnixNS != b.Observation.SimulationAnchorUnixNS || a.Observation.BlueprintSHA256 != b.Observation.BlueprintSHA256 {
		return ErrRefused
	}
	if c.SampleClockDomain != spatialrecord.ClockDomain(a.Observation.RunID) {
		return ErrRefused
	}
	for _, x := range []robotspatial.Position{a, b} {
		if !digest(x.RecordSHA256) || !digest(x.EnvelopeSHA256) || x.TimingErrorBound < 0 || x.TimingErrorBound > 250*time.Millisecond || !c.PhysicalLatest.Before(x.PhysicalValidUntil) || !c.SampleTime.Before(x.SampleValidUntil) || time.Unix(0, x.Observation.CapturedUnixNS).After(c.PhysicalLatest) || x.Observation.SampleTime().After(c.SampleTime) || x.PhysicalValidUntil.After(x.Observation.PhysicalUntil()) || x.SampleValidUntil.After(x.Observation.SampleTime().Add(x.Observation.Lifetime())) {
			return ErrUnavailable
		}
	}
	skew := a.Observation.SampleTime().Sub(b.Observation.SampleTime())
	if skew < 0 {
		skew = -skew
	}
	if skew+a.TimingErrorBound+b.TimingErrorBound > 250*time.Millisecond {
		return ErrUnavailable
	}
	// Recompute the position covariance bound rather than trusting a convenient
	// relative-distance field supplied by an adapter.
	for i := 0; i < 3; i++ {
		for j := 0; j < 3; j++ {
			v := p.Relative.PositionCovariance[i*3+j]
			want := 2 * (a.Observation.Covariance[i*6+j] + b.Observation.Covariance[i*6+j])
			if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v-want) > 1e-8 {
				return ErrRefused
			}
		}
	}
	return nil
}

func distance(a, b []float64) float64 {
	sum := 0.
	for i := 0; i < 3; i++ {
		d := a[i] - b[i]
		sum += d * d
	}
	return math.Sqrt(sum)
}

func (m *Manager) Status(ctx context.Context, actor, id string) (State, error) {
	m.mu.Lock()
	if m.stopped {
		t, ok := m.tasks[id]
		m.mu.Unlock()
		if !ok || (actor != t.state.Request.FromID && actor != t.state.Request.ToID) {
			return State{}, ErrRefused
		}
		// Stop is irreversible; terminal state no longer changes after it.
		return clone(t.state), nil
	}
	m.mu.Unlock()
	c, e := m.readClock(ctx)
	if e != nil {
		return State{}, e
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[id]
	if !ok || (actor != t.state.Request.FromID && actor != t.state.Request.ToID) {
		return State{}, ErrRefused
	}
	m.expireLocked(t, c)
	m.expireReadinessLocked(t, c)
	return clone(t.state), nil
}

func (m *Manager) Cancel(ctx context.Context, actor, id string) (State, error) {
	if e := ctx.Err(); e != nil {
		return State{}, e
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[id]
	if !ok || (actor != t.state.Request.FromID && actor != t.state.Request.ToID) {
		return State{}, ErrRefused
	}
	if !terminal(t.state.Phase) {
		t.state.Phase = Canceled
		t.state.Reason = "participant canceled"
		clearReadiness(t)
		t.state.Goal = nil
		t.revision++
	}
	return clone(t.state), nil
}

// Stop revokes all current and queued requests. It does not wait for external
// reads and cannot be undone. The owning controller must also stop its motors.
func (m *Manager) Stop() { m.mu.Lock(); defer m.mu.Unlock(); m.stopLocked("operator Stop") }
func (m *Manager) stopLocked(reason string) {
	m.stopped = true
	for _, t := range m.tasks {
		if !terminal(t.state.Phase) {
			t.state.Phase = Canceled
			t.state.Reason = reason
			clearReadiness(t)
			t.state.Goal = nil
			t.revision++
		}
	}
}

func (m *Manager) snapshot(ctx context.Context, actor, id string) (State, uint64, error) {
	c, e := m.readClock(ctx)
	if e != nil {
		return State{}, 0, e
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, e := m.currentLocked(actor, id, c)
	if e != nil {
		return State{}, 0, e
	}
	m.expireReadinessLocked(t, c)
	return clone(t.state), t.revision, nil
}
func (m *Manager) currentLocked(actor, id string, c robotspatial.Clock) (*interaction, error) {
	if m.stopped {
		return nil, ErrStopped
	}
	t, ok := m.tasks[id]
	if !ok || (actor != t.state.Request.FromID && actor != t.state.Request.ToID) {
		return nil, ErrRefused
	}
	m.expireLocked(t, c)
	if terminal(t.state.Phase) {
		return nil, ErrRefused
	}
	return t, nil
}
func (m *Manager) commitLocked(actor, id string, revision uint64, c robotspatial.Clock) (*interaction, error) {
	t, e := m.currentLocked(actor, id, c)
	if e != nil {
		return nil, e
	}
	if t.revision != revision {
		return nil, ErrConflict
	}
	return t, nil
}
func (m *Manager) expireLocked(t *interaction, c robotspatial.Clock) {
	if !terminal(t.state.Phase) && (!c.PhysicalLatest.Before(time.Unix(0, t.state.Request.ExpiresUnixNS)) || !c.PhysicalLatest.Before(m.config.ExpiresAt)) {
		t.state.Phase = Expired
		t.state.Reason = "original request lease expired"
		clearReadiness(t)
		t.state.Goal = nil
		t.revision++
	}
}
func clearReadiness(t *interaction) {
	t.ready = map[string]VerifiedEvidence{}
	t.state.RequesterReady = false
	t.state.HelperReady = false
}
func (m *Manager) expireReadinessLocked(t *interaction, c robotspatial.Clock) {
	if terminal(t.state.Phase) {
		return
	}
	changed := false
	for id, e := range t.ready {
		if !c.PhysicalLatest.Before(e.ValidUntil) {
			delete(t.ready, id)
			changed = true
		}
	}
	if changed {
		t.state.RequesterReady = t.ready[t.state.Request.FromID].Kind != ""
		t.state.HelperReady = t.ready[t.state.Request.ToID].Kind != ""
		if t.state.Phase == RendezvousReady {
			t.state.Phase = Waiting
		}
		t.revision++
	}
}
func clone(s State) State {
	if s.Goal != nil {
		g := *s.Goal
		s.Goal = &g
	}
	if s.Acquisition != nil {
		e := *s.Acquisition
		s.Acquisition = &e
	}
	if s.Release != nil {
		e := *s.Release
		s.Release = &e
	}
	return s
}
