package robotinteraction

import (
	"context"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/world/production/robotspatial"
)

// Ready records one participant's independently verified stationary readiness.
// Both robots must be within the measured rendezvous envelope. For a handoff,
// the offerer must still hold the object and the receiver must be able to grasp.
func (m *Manager) Ready(ctx context.Context, actor, id string, ref EvidenceRef) (State, error) {
	s, rev, e := m.snapshot(ctx, actor, id)
	if e != nil {
		return State{}, e
	}
	if s.Phase != Approaching && s.Phase != Waiting && s.Phase != RendezvousReady {
		return s, ErrRefused
	}
	if e = m.recheckPrerequisites(ctx, actor, id, rev); e != nil {
		return s, e
	}
	p, ev, c, e := m.readEvidence(ctx, actor, s, ref)
	if e != nil {
		return s, e
	}
	if ev.Kind != "ready" || !ev.Stationary || (s.Request.Kind == Handoff && (!ev.GripperReady || ev.ObjectHeld != (actor == s.Request.FromID))) {
		return s, ErrRefused
	}
	if e = m.atRendezvous(s.Request, p); e != nil {
		return s, e
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, e := m.commitLocked(actor, id, rev, c)
	if e != nil {
		return State{}, e
	}
	if ev.CapturedAt.Before(t.acceptedAt) || m.usedEvidence[ref] || t.evidenceCount >= 64 {
		return clone(t.state), ErrRefused
	}
	m.expireReadinessLocked(t, c)
	t.ready[actor] = ev
	m.usedEvidence[ref] = true
	t.evidenceCount++
	t.state.RequesterReady = t.ready[s.Request.FromID].Kind != ""
	t.state.HelperReady = t.ready[s.Request.ToID].Kind != ""
	t.state.Phase = Waiting
	if t.state.RequesterReady && t.state.HelperReady {
		t.state.Phase = RendezvousReady
	}
	t.revision++
	return clone(t.state), nil
}

// Confirm only accepts host-resolved evidence. Receiver acquisition must precede
// an independent offerer release. Proximity, task completion and gripper command
// acknowledgement alone can never establish custody.
func (m *Manager) Confirm(ctx context.Context, actor, id string, ref EvidenceRef) (State, error) {
	s, rev, e := m.snapshot(ctx, actor, id)
	if e != nil {
		return State{}, e
	}
	if s.Phase != RendezvousReady && s.Phase != Acquired {
		return s, ErrRefused
	}
	if e = m.recheckPrerequisites(ctx, actor, id, rev); e != nil {
		return s, e
	}
	p, ev, c, e := m.readEvidence(ctx, actor, s, ref)
	if e != nil {
		return s, e
	}
	if e = m.atRendezvous(s.Request, p); e != nil {
		return s, e
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, e := m.commitLocked(actor, id, rev, c)
	if e != nil {
		return State{}, e
	}
	m.expireReadinessLocked(t, c)
	if !t.state.RequesterReady || !t.state.HelperReady || m.usedEvidence[ref] || t.evidenceCount >= 64 {
		return clone(t.state), ErrRefused
	}
	for _, ready := range t.ready {
		if ev.CapturedAt.Before(ready.CapturedAt) {
			return clone(t.state), ErrRefused
		}
	}
	switch {
	case s.Request.Kind == Help && s.Phase == RendezvousReady && actor == s.Request.ToID && ev.Kind == "help_completed":
		t.state.Phase = Completed
	case s.Request.Kind == Handoff && s.Phase == RendezvousReady && actor == s.Request.ToID && ev.Kind == "acquired" && ev.ObjectHeld:
		t.acquisition = &ev
		copy := ref
		t.state.Acquisition = &copy
		t.state.Phase = Acquired
	case s.Request.Kind == Handoff && s.Phase == Acquired && actor == s.Request.FromID && ev.Kind == "released" && !ev.ObjectHeld:
		acq := t.acquisition
		if acq == nil || ev.CapturedAt.Before(acq.CapturedAt) || !c.PhysicalLatest.Before(acq.ValidUntil) || ref.SHA256 == acq.Ref.SHA256 || ref.RecordID == acq.Ref.RecordID {
			return clone(t.state), ErrRefused
		}
		copy := ref
		t.state.Release = &copy
		t.state.CustodyRobotID = s.Request.ToID
		t.state.Phase = Completed
	default:
		return clone(t.state), ErrRefused
	}
	m.usedEvidence[ref] = true
	t.evidenceCount++
	t.revision++
	if t.state.Phase == Completed {
		t.state.Goal = nil
		clearReadiness(t)
	}
	return clone(t.state), nil
}

// Original references remain subject to present source authority. Re-reading
// them must not replace their original capture or extend their lease.
func (m *Manager) recheckPrerequisites(ctx context.Context, actor, id string, revision uint64) error {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return ErrStopped
	}
	t, ok := m.tasks[id]
	if !ok || (actor != t.state.Request.FromID && actor != t.state.Request.ToID) {
		m.mu.Unlock()
		return ErrRefused
	}
	if t.revision != revision {
		m.mu.Unlock()
		return ErrConflict
	}
	prior := make([]VerifiedEvidence, 0, 3)
	for _, v := range t.ready {
		prior = append(prior, v)
	}
	if t.acquisition != nil {
		prior = append(prior, *t.acquisition)
	}
	m.mu.Unlock()
	if m.config.VerifyEvidence == nil {
		return ErrRefused
	}
	for _, v := range prior {
		now, e := m.config.VerifyEvidence(ctx, v.RobotID, v.Ref)
		if e != nil {
			return e
		}
		// Compare all interpreted fields, including immutable physical timestamps.
		if !now.CapturedAt.Equal(v.CapturedAt) || !now.ValidUntil.Equal(v.ValidUntil) {
			return ErrRefused
		}
		now.CapturedAt = v.CapturedAt
		now.ValidUntil = v.ValidUntil
		if now != v {
			return ErrRefused
		}
	}
	return nil
}

func (m *Manager) readEvidence(ctx context.Context, actor string, s State, ref EvidenceRef) (robotspatial.Pair, VerifiedEvidence, robotspatial.Clock, error) {
	var p robotspatial.Pair
	var ev VerifiedEvidence
	var c robotspatial.Clock
	if m.config.VerifyEvidence == nil || !bounded(ref.RecordID) || !digest(ref.SHA256) {
		return p, ev, c, fmt.Errorf("%w: independent evidence verifier required", ErrRefused)
	}
	p, e := m.config.Positions.QueryPair(ctx, s.Request.FromID, s.Request.ToID)
	if e != nil {
		return p, ev, c, e
	}
	ev, e = m.config.VerifyEvidence(ctx, actor, ref)
	if e != nil {
		return p, ev, c, e
	}
	c, e = m.readClock(ctx)
	if e != nil {
		return p, ev, c, e
	}
	if e = m.validatePair(s.Request, p, c); e != nil {
		return p, ev, c, e
	}
	if ev.Ref != ref || ev.RobotID != actor || ev.RequestID != s.Request.ID || ev.Generation != s.Request.Generation || ev.ObjectID != s.Request.ObjectID || ev.CapturedAt.Before(time.Unix(0, s.Request.IssuedUnixNS)) || ev.CapturedAt.After(c.PhysicalEarliest) || !c.PhysicalLatest.Before(ev.ValidUntil) || ev.ValidUntil.After(ev.CapturedAt.Add(EvidenceLifetime)) || ev.ValidUntil.After(time.Unix(0, s.Request.ExpiresUnixNS)) {
		return p, ev, c, ErrRefused
	}
	return p, ev, c, nil
}

func (m *Manager) atRendezvous(r Request, p robotspatial.Pair) error {
	g, e := m.goal(r, p)
	if e != nil {
		return e
	}
	d := distance(p.Requester.Observation.PositionM, p.Helper.Observation.PositionM)
	minDistance := m.robots[r.FromID].BodyRadiusM + m.robots[r.ToID].BodyRadiusM + 0.1 + g.UncertaintyPaddingM
	if d < minDistance || d > g.StandoffM+0.15 || (r.Kind == Handoff && d+g.UncertaintyPaddingM > m.robots[r.FromID].ReachM+m.robots[r.ToID].ReachM) {
		return fmt.Errorf("%w: robots are outside the measured rendezvous envelope", ErrUnavailable)
	}
	return nil
}
