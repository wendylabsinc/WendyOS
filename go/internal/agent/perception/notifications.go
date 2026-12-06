package perception

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	bolt "go.etcd.io/bbolt"
)

// Rules are operator configuration, never learned from captions or speech.
// An empty user list records alerts locally without contacting Wendy Cloud.
type NotificationRule struct {
	ID            string   `json:"id"`
	Title         string   `json:"title"`
	Channel       *Channel `json:"channel,omitempty"`
	ExpectationID string   `json:"expectation_id,omitempty"`
	Condition     string   `json:"condition"`
	Threshold     *float64 `json:"threshold,omitempty"`
	Unit          string   `json:"unit,omitempty"`
	DwellMS       int64    `json:"dwell_ms"`
	RecoveryMS    int64    `json:"recovery_ms"`
	CooldownMS    int64    `json:"cooldown_ms"`
	UserIDs       []string `json:"user_ids,omitempty"`
}

func (r NotificationRule) Validate() error {
	if r.ID == "" || len(r.ID) > 128 || strings.ContainsAny(r.ID, "\x00\r\n") || r.Title == "" || strings.TrimSpace(r.Title) != r.Title || len(r.Title) > 113 || strings.IndexFunc(r.Title, unicode.IsControl) >= 0 {
		return errors.New("notification rule needs an ID and a short title")
	}
	if r.DwellMS < 1000 || r.DwellMS > 86400000 || r.RecoveryMS < 1000 || r.RecoveryMS > 86400000 || r.CooldownMS < 1000 || r.CooldownMS > 86400000 {
		return errors.New("notification dwell, recovery and cooldown must be 1 second to 24 hours")
	}
	if len(r.UserIDs) > 10 {
		return errors.New("notification rules allow at most 10 explicit user IDs")
	}
	seen := map[string]bool{}
	for _, id := range r.UserIDs {
		if strings.TrimSpace(id) != id || id == "" || len(id) > 128 || strings.ContainsAny(id, "\x00\r\n") || seen[id] {
			return errors.New("invalid or duplicate notification user ID")
		}
		for _, c := range id {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-._:", c)) {
				return errors.New("notification user IDs must contain safe ASCII identifiers")
			}
		}
		seen[id] = true
	}
	if r.Condition == "expectation_overdue" {
		if r.Channel != nil || r.ExpectationID == "" || len(r.ExpectationID) > 128 {
			return errors.New("expectation notification requires only expectation_id")
		}
	} else {
		if r.Channel == nil || r.ExpectationID != "" {
			return errors.New("notification requires only a channel")
		}
		if err := r.Channel.validate(); err != nil {
			return err
		}
		if strings.IndexFunc(r.Channel.Entity, unicode.IsControl) >= 0 {
			return errors.New("notification entity must contain no control characters")
		}
	}
	switch r.Condition {
	case "above", "below":
		if r.Threshold == nil || math.IsNaN(*r.Threshold) || math.IsInf(*r.Threshold, 0) || math.Abs(*r.Threshold) > 1e100 || r.Unit == "" || len(r.Unit) > 64 {
			return errors.New("numeric notification requires a finite threshold and unit")
		}
	case "stale", "anomaly", "expectation_overdue":
		if r.Threshold != nil {
			return errors.New("threshold applies only to above/below")
		}
	default:
		return errors.New("notification condition must be above, below, stale, anomaly or expectation_overdue")
	}
	return nil
}

type Incident struct {
	RuleID          string    `json:"rule_id"`
	Active          bool      `json:"active"`
	Since           time.Time `json:"since,omitempty"`
	RecoveringSince time.Time `json:"recovering_since,omitempty"`
	LastOpened      time.Time `json:"last_opened,omitempty"`
	LastEvaluated   time.Time `json:"last_evaluated,omitempty"`
	Assessment      string    `json:"assessment"`
	OpeningID       string    `json:"opening_id,omitempty"`
}

type Notification struct {
	ID            string    `json:"id"`
	RuleID        string    `json:"rule_id"`
	IncidentID    string    `json:"incident_id"`
	Kind          string    `json:"kind"`
	Title         string    `json:"title"`
	Body          string    `json:"body"`
	Channel       Channel   `json:"channel"`
	ObservationID string    `json:"observation_id,omitempty"`
	TimelineID    string    `json:"timeline_id,omitempty"`
	At            time.Time `json:"at"`
	ExpiresAt     time.Time `json:"expires_at"`
	UserIDs       []string  `json:"user_ids,omitempty"`
	Delivery      string    `json:"delivery"`
	Attempts      uint64    `json:"attempts"`
	NextAttempt   time.Time `json:"next_attempt,omitempty"`
	Detail        string    `json:"detail,omitempty"`
}

func (s *Store) ConfigureNotifications(rules []NotificationRule) error {
	if len(rules) > 64 {
		return errors.New("at most 64 notification rules")
	}
	seen := map[string]NotificationRule{}
	for _, r := range rules {
		if err := r.Validate(); err != nil {
			return err
		}
		if _, ok := seen[r.ID]; ok {
			return errors.New("duplicate notification rule")
		}
		seen[r.ID] = r
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("notification_rules"))
		changed := map[string]bool{}
		if err := b.ForEach(func(k, v []byte) error {
			r, exists := seen[string(k)]
			raw, _ := json.Marshal(r)
			if !exists || string(raw) != string(v) {
				changed[string(k)] = true
			}
			return nil
		}); err != nil {
			return err
		}
		for id := range changed {
			if err := b.Delete([]byte(id)); err != nil {
				return err
			}
			if err := tx.Bucket([]byte("incidents")).Delete([]byte(id)); err != nil {
				return err
			}
		}
		for _, r := range rules {
			if err := put(tx, "notification_rules", r.ID, r); err != nil {
				return err
			}
		}
		return tx.Bucket([]byte("notifications")).ForEach(func(k, v []byte) error {
			var n Notification
			if err := json.Unmarshal(v, &n); err != nil {
				return err
			}
			if changed[n.RuleID] && (n.Delivery == "queued" || n.Delivery == "attempting") {
				n.Delivery = "cancelled"
				n.Detail = "Rule or recipients changed; an earlier attempt may already have reached Cloud"
				return put(tx, "notifications", string(k), n)
			}
			return nil
		})
	})
}

func (s *Store) notificationAssessment(tx *bolt.Tx, r NotificationRule, now time.Time) (string, State, error) {
	if r.Condition == "expectation_overdue" {
		e, exists, err := get[ExpectationState](tx, "expectations", r.ExpectationID)
		if err != nil || !exists {
			return "unknown", State{}, err
		}
		state, _, err := get[State](tx, "states", e.Rule.Target.Key())
		if err != nil {
			return "unknown", state, err
		}
		// A historic overdue conclusion remains useful, but cannot extend the
		// notification dwell or confirm recovery when coverage is now absent.
		trigger, _, err := get[State](tx, "states", e.Rule.Trigger.Key())
		if err != nil {
			return "unknown", state, err
		}
		if trigger.LastGapAt.After(state.LastGapAt) {
			state.LastGapAt = trigger.LastGapAt
		}
		if !state.Fresh(now) || !trigger.Fresh(now) {
			return "unknown", state, nil
		}
		switch e.Status {
		case "overdue":
			return "problem", state, nil
		case "satisfied", "waiting":
			return "normal", state, nil
		default:
			return "unknown", state, nil
		}
	}
	state, exists, err := get[State](tx, "states", r.Channel.Key())
	if err != nil || !exists {
		return "unknown", state, err
	}
	if r.Condition == "stale" {
		status := stateStatus(state, now)
		if status == "stale" || status == "unavailable" {
			return "problem", state, nil
		}
		if status == "observed" {
			return "normal", state, nil
		}
		return "unknown", state, nil
	}
	if !state.Fresh(now) {
		return "unknown", state, nil
	}
	problem := state.Anomaly
	if r.Condition == "above" || r.Condition == "below" {
		v := state.Observation.Value.Number
		if v == nil || state.Observation.Unit != r.Unit {
			return "unknown", state, nil
		}
		problem = r.Condition == "above" && *v > *r.Threshold || r.Condition == "below" && *v < *r.Threshold
	}
	if problem {
		return "problem", state, nil
	}
	return "normal", state, nil
}

func (s *Store) evaluateNotifications(tx *bolt.Tx, now time.Time) error {
	return tx.Bucket([]byte("notification_rules")).ForEach(func(k, v []byte) error {
		var rule NotificationRule
		if err := json.Unmarshal(v, &rule); err != nil {
			return err
		}
		i, _, err := get[Incident](tx, "incidents", rule.ID)
		if err != nil {
			return err
		}
		i.RuleID = rule.ID
		assessment, state, err := s.notificationAssessment(tx, rule, now)
		if err != nil {
			return err
		}
		gap := !i.LastEvaluated.IsZero() && (now.Sub(i.LastEvaluated) > 2*time.Second || now.Before(i.LastEvaluated))
		if !i.Since.IsZero() && state.LastGapAt.After(i.Since) {
			gap = true
		}
		if !i.RecoveringSince.IsZero() && state.LastGapAt.After(i.RecoveringSince) {
			gap = true
		}
		if gap {
			i.Since = time.Time{}
			i.RecoveringSince = time.Time{}
		}
		i.LastEvaluated, i.Assessment = now, assessment
		switch assessment {
		case "unknown":
			i.Since = time.Time{}
			i.RecoveringSince = time.Time{}
		case "problem":
			i.RecoveringSince = time.Time{}
			if i.Since.IsZero() {
				i.Since = now
			}
			if !i.Active && now.Sub(i.Since) >= time.Duration(rule.DwellMS)*time.Millisecond && (i.LastOpened.IsZero() || now.Sub(i.LastOpened) >= time.Duration(rule.CooldownMS)*time.Millisecond) {
				n, err := s.enqueueNotification(tx, rule, i, state, "opened", now)
				if err != nil {
					return err
				}
				if n != nil {
					i.Active = true
					i.LastOpened = now
					i.OpeningID = n.ID
				}
			}
		case "normal":
			i.Since = time.Time{}
			if i.Active {
				if i.RecoveringSince.IsZero() {
					i.RecoveringSince = now
				}
				if now.Sub(i.RecoveringSince) >= time.Duration(rule.RecoveryMS)*time.Millisecond {
					n, err := s.enqueueNotification(tx, rule, i, state, "recovered", now)
					if err != nil {
						return err
					}
					if n != nil {
						i.Active = false
						i.RecoveringSince = time.Time{}
					}
				}
			}
		}
		return put(tx, "incidents", rule.ID, i)
	})
}

func (s *Store) enqueueNotification(tx *bolt.Tx, rule NotificationRule, incident Incident, state State, kind string, now time.Time) (*Notification, error) {
	b := tx.Bucket([]byte("notifications"))
	count := memoryCounter(tx, "notifications_count")
	if count >= 1024 {
		c := b.Cursor()
		removed := false
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var old Notification
			if err := json.Unmarshal(v, &old); err != nil {
				return nil, err
			}
			if old.Delivery != "queued" && old.Delivery != "attempting" {
				if err := b.Delete(k); err != nil {
					return nil, err
				}
				removed = true
				count--
				break
			}
		}
		if !removed {
			return nil, putMemoryCounter(tx, "notifications_backpressure", memoryCounter(tx, "notifications_backpressure")+1)
		}
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return nil, err
	}
	n := Notification{ID: id.String(), RuleID: rule.ID, IncidentID: incident.OpeningID, Kind: kind, Title: rule.Title, Channel: state.Observation.Channel, ObservationID: state.Observation.ID, At: now, ExpiresAt: now.Add(15 * time.Minute), UserIDs: rule.UserIDs, Delivery: "local"}
	if kind == "opened" {
		n.IncidentID = n.ID
		n.Body = fmt.Sprintf("%s on %s persisted for at least %d seconds. Inspect the perception timeline for readings and coverage.", rule.Condition, n.Channel.Entity, rule.DwellMS/1000)
	} else {
		n.Body = fmt.Sprintf("%s on %s cleared for at least %d seconds under observed coverage.", rule.Condition, n.Channel.Entity, rule.RecoveryMS/1000)
	}
	if n.Channel.Origin == "replayed" || n.Channel.Origin == "simulated" {
		n.Title = "[Test] " + n.Title
	}
	if len(rule.UserIDs) > 0 {
		n.Delivery = "queued"
	}
	if key := tx.Bucket([]byte("timeline_active")).Get([]byte(n.Channel.Key())); key != nil {
		var e TimelineEntry
		if raw := tx.Bucket([]byte("timeline")).Get(key); raw != nil {
			if err := json.Unmarshal(raw, &e); err != nil {
				return nil, err
			}
			n.TimelineID = e.ID
		}
	}
	seq, err := b.NextSequence()
	if err != nil {
		return nil, err
	}
	if err := put(tx, "notifications", string(sequenceKey(seq)), n); err != nil {
		return nil, err
	}
	if err := putMemoryCounter(tx, "notifications_count", count+1); err != nil {
		return nil, err
	}
	return &n, nil
}

type NotificationSender interface {
	Send(context.Context, Notification) (string, error)
}

// DeliverNotification has one caller. A crash or uncertain reply reuses the
// persisted UUID and body; ALREADY_EXISTS stops retrying without claiming push
// delivery. Retries never generate a replacement notification ID.
func (s *Store) DeliverNotification(ctx context.Context, sender NotificationSender, now time.Time) (bool, error) {
	var selected *Notification
	var key []byte
	err := s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("notifications")).ForEach(func(k, v []byte) error {
			if selected != nil {
				return nil
			}
			var n Notification
			if err := json.Unmarshal(v, &n); err != nil {
				return err
			}
			if n.Delivery != "queued" && n.Delivery != "attempting" {
				return nil
			}
			if !now.Before(n.ExpiresAt) {
				n.Delivery = "expired"
				n.Detail = "Delivery window expired; earlier attempts may have reached Cloud"
				return put(tx, "notifications", string(k), n)
			}
			if now.Before(n.NextAttempt) {
				return nil
			}
			n.Delivery = "attempting"
			n.Attempts++
			n.NextAttempt = now.Add(time.Minute)
			if err := put(tx, "notifications", string(k), n); err != nil {
				return err
			}
			selected = &n
			key = append([]byte(nil), k...)
			return nil
		})
	})
	if err != nil || selected == nil {
		return false, err
	}
	outcome, sendErr := sender.Send(ctx, *selected)
	err = s.db.Update(func(tx *bolt.Tx) error {
		n := *selected
		if sendErr != nil {
			n.Delivery = "queued"
			n.Detail = "Acknowledgement unavailable; retrying the same notification ID"
			n.NextAttempt = now.Add(time.Duration(1<<min(n.Attempts, 8)) * time.Second)
		} else {
			switch outcome {
			case "accepted", "unconfirmed", "rejected":
				n.Delivery = outcome
				n.Detail = "Cloud acknowledgement does not establish that the recipient saw a push"
			default:
				return errors.New("invalid notification sender outcome")
			}
		}
		return put(tx, "notifications", string(key), n)
	})
	return true, errors.Join(sendErr, err)
}

func (s *Store) Notifications(limit int, origin string) (map[string]any, error) {
	if limit < 1 || limit > 100 {
		return nil, errors.New("notification limit must be 1..100")
	}
	rows := []Notification{}
	incidents := []Incident{}
	var backpressure uint64
	err := s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket([]byte("notifications")).Cursor()
		for k, v := c.Last(); k != nil && len(rows) < limit; k, v = c.Prev() {
			var n Notification
			if err := json.Unmarshal(v, &n); err != nil {
				return err
			}
			if timelineOriginMatches(origin, n.Channel.Origin) {
				n.UserIDs = nil
				rows = append(rows, n)
			}
		}
		backpressure = memoryCounter(tx, "notifications_backpressure")
		return tx.Bucket([]byte("incidents")).ForEach(func(k, v []byte) error {
			var i Incident
			if err := json.Unmarshal(v, &i); err != nil {
				return err
			}
			r, _, err := get[NotificationRule](tx, "notification_rules", string(k))
			if err != nil {
				return err
			}
			channel := r.Channel
			if channel == nil {
				e, exists, err := get[ExpectationState](tx, "expectations", r.ExpectationID)
				if err != nil {
					return err
				}
				if !exists {
					return nil
				}
				channel = &e.Rule.Target
			}
			if timelineOriginMatches(origin, channel.Origin) {
				incidents = append(incidents, i)
			}
			return nil
		})
	})
	return map[string]any{"notifications": rows, "incidents": incidents, "backpressure": backpressure, "retained_limit": 1024}, err
}
