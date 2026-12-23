package perception

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// Expectation describes a testable response to a condition, such as room
// temperature falling after cooling starts. It does not assert causation.
type Expectation struct {
	ID                string  `json:"id"`
	Trigger           Channel `json:"trigger"`
	When              Value   `json:"when"`
	Target            Channel `json:"target"`
	Direction         string  `json:"direction"`
	MinDelta          float64 `json:"min_delta"`
	WithinMS          int64   `json:"within_ms"`
	AllowedLatenessMS int64   `json:"allowed_lateness_ms"`
}

func (r Expectation) Validate() error {
	if r.ID == "" || len(r.ID) > 128 || strings.ContainsAny(r.ID, "\x00\r\n") {
		return errors.New("expectation requires an ID of 1..128 bytes")
	}
	if err := r.Trigger.validate(); err != nil {
		return err
	}
	if err := r.Target.validate(); err != nil {
		return err
	}
	if err := r.When.validate(); err != nil {
		return err
	}
	if r.Trigger.Origin != r.Target.Origin && (r.Trigger.Origin == "simulated" || r.Trigger.Origin == "replayed" || r.Target.Origin == "simulated" || r.Target.Origin == "replayed") {
		return errors.New("expectation inputs must have the same origin")
	}
	switch r.Direction {
	case "increase", "decrease", "change":
	default:
		return errors.New("expectation direction must be increase, decrease or change")
	}
	if r.MinDelta < 0 || math.IsNaN(r.MinDelta) || math.IsInf(r.MinDelta, 0) || r.MinDelta > 1e100 || r.Direction != "change" && r.MinDelta == 0 {
		return errors.New("expectation needs a finite positive numeric delta")
	}
	if r.WithinMS < 100 || r.WithinMS > 86400000 {
		return errors.New("expectation window must be 100 ms to 24 hours")
	}
	if r.AllowedLatenessMS < 0 || r.AllowedLatenessMS > 60000 {
		return errors.New("allowed lateness must be 0..60000 ms")
	}
	return nil
}

type ExpectationState struct {
	Rule              Expectation `json:"rule"`
	Status            string      `json:"status"`
	StartedAt         time.Time   `json:"started_at,omitempty"`
	Deadline          time.Time   `json:"deadline,omitempty"`
	TriggerID         string      `json:"trigger_id,omitempty"`
	BaselineID        string      `json:"baseline_id,omitempty"`
	LatestID          string      `json:"latest_id,omitempty"`
	Baseline          Value       `json:"baseline"`
	Unit              string      `json:"unit,omitempty"`
	TargetEpoch       string      `json:"target_epoch,omitempty"`
	TargetValidUntil  time.Time   `json:"target_valid_until,omitempty"`
	TriggerValidUntil time.Time   `json:"trigger_valid_until,omitempty"`
	Latched           bool        `json:"latched"`
}

func (s *Store) SetExpectation(rule Expectation) error {
	if err := rule.Validate(); err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("rules"))
		encoded, err := encode(rule)
		if err != nil {
			return err
		}
		if bytes.Equal(b.Get([]byte(rule.ID)), encoded) {
			return nil
		}
		if b.Get([]byte(rule.ID)) == nil && b.Stats().KeyN >= 256 {
			return ErrCapacity
		}
		if err := put(tx, "rules", rule.ID, rule); err != nil {
			return err
		}
		return put(tx, "expectations", rule.ID, ExpectationState{Rule: rule, Status: "waiting"})
	})
}

func (s *Store) Expectations() ([]ExpectationState, error) {
	rows := []ExpectationState{}
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("expectations")).ForEach(func(_, v []byte) error {
			var state ExpectationState
			if err := json.Unmarshal(v, &state); err != nil {
				return err
			}
			rows = append(rows, state)
			return nil
		})
	})
	return rows, err
}

func (s *Store) evaluateRules(tx *bolt.Tx, now time.Time) error {
	return tx.Bucket([]byte("rules")).ForEach(func(k, v []byte) error {
		var rule Expectation
		if err := json.Unmarshal(v, &rule); err != nil {
			return err
		}
		state, ok, err := get[ExpectationState](tx, "expectations", string(k))
		if err != nil {
			return err
		}
		if !ok {
			state = ExpectationState{Rule: rule, Status: "waiting"}
		}
		trigger, haveTrigger, err := get[State](tx, "states", rule.Trigger.Key())
		if err != nil {
			return err
		}
		target, haveTarget, err := get[State](tx, "states", rule.Target.Key())
		if err != nil {
			return err
		}
		oldStatus := state.Status
		if haveTrigger && trigger.Fresh(now) && !same(trigger.Observation.Value, rule.When, 0) {
			state = ExpectationState{Rule: rule, Status: "waiting"}
		} else if (!haveTrigger || !trigger.Fresh(now)) && (state.Deadline.IsZero() || now.Before(state.Deadline)) {
			if state.Status == "pending" {
				state.Status = "unknown"
				state.Latched = true
			}
		} else if !state.Latched && state.Status != "pending" {
			if !haveTarget || !target.Fresh(now) {
				state.Status = "unknown"
			} else {
				state = ExpectationState{Rule: rule, Status: "pending", StartedAt: now, Deadline: now.Add(time.Duration(rule.WithinMS) * time.Millisecond), TriggerID: trigger.Observation.ID, BaselineID: target.Observation.ID, LatestID: target.Observation.ID, Baseline: target.Observation.Value, Unit: target.Observation.Unit, TargetEpoch: target.Observation.Epoch, TargetValidUntil: validUntil(target), TriggerValidUntil: validUntil(trigger)}
			}
		} else if state.Status == "pending" {
			gapInWindow := func(at time.Time) bool { return at.After(state.StartedAt) && !at.After(state.Deadline) }
			if !haveTarget || gapInWindow(target.LastGapAt) || gapInWindow(trigger.LastGapAt) || target.Observation.Unit != state.Unit || target.Observation.Epoch != state.TargetEpoch {
				state.Status, state.Latched = "unknown", true
			} else {
				if !target.Observation.At.After(state.Deadline) {
					state.LatestID = target.Observation.ID
					state.TargetValidUntil = validUntil(target)
				}
				if !trigger.Observation.At.After(state.Deadline) {
					state.TriggerValidUntil = validUntil(trigger)
				}
				// A delayed tick cannot claim a response outside the deadline
				// satisfied the expectation. Missing deadline coverage is unknown.
				inWindow := !target.Observation.At.After(state.Deadline)
				if inWindow && target.Fresh(target.Observation.At) && expectationSatisfied(rule, state.Baseline, target.Observation.Value) {
					state.Status, state.Latched = "satisfied", true
				} else if !now.Before(state.Deadline.Add(time.Duration(rule.AllowedLatenessMS) * time.Millisecond)) {
					state.Status, state.Latched = "overdue", true
					if state.TargetValidUntil.Before(state.Deadline) || state.TriggerValidUntil.Before(state.Deadline) {
						state.Status = "unknown"
					}
					if state.Status == "overdue" {
						if err := s.attend(tx, target, "expected_change_missing", 90, now); err != nil {
							return err
						}
					}
				}
			}
		}
		if state.Status != oldStatus {
			if haveTarget {
				if err := s.rememberFinding(tx, state, target, now); err != nil {
					return err
				}
			}
			if err := s.event(tx, Event{Kind: "expectation_" + state.Status, At: now, Channel: rule.Target, ObservationID: state.LatestID, PreviousID: state.BaselineID, Detail: rule.ID}); err != nil {
				return err
			}
		}
		return put(tx, "expectations", rule.ID, state)
	})
}

func validUntil(s State) time.Time {
	if s.Observation.Quality != "good" || s.Observation.ClockErrorMS == nil || s.Observation.Uncertain {
		return s.Observation.At
	}
	return s.Observation.At.Add(time.Duration(float64(s.Observation.ValidForMS)-*s.Observation.ClockErrorMS) * time.Millisecond)
}

func expectationSatisfied(rule Expectation, before, after Value) bool {
	if rule.Direction == "change" {
		return !same(before, after, rule.MinDelta)
	}
	if before.Number == nil || after.Number == nil {
		return false
	}
	delta := *after.Number - *before.Number
	if rule.Direction == "decrease" {
		return delta <= -rule.MinDelta
	}
	return delta >= rule.MinDelta
}
