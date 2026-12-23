package perception

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	bolt "go.etcd.io/bbolt"
)

type Attention struct {
	Channel         Channel   `json:"channel"`
	ObservationID   string    `json:"observation_id"`
	Reason          string    `json:"reason"`
	Priority        int       `json:"priority"`
	RequestedAt     time.Time `json:"requested_at"`
	LastCompletedAt time.Time `json:"last_completed_at,omitempty"`
	Pending         bool      `json:"pending"`
	Lease           string    `json:"lease,omitempty"`
	LeaseUntil      time.Time `json:"lease_until,omitempty"`
}

func (s *Store) attend(tx *bolt.Tx, state State, reason string, priority int, now time.Time) error {
	key := state.Observation.Channel.Key()
	old, exists, err := get[Attention](tx, "attention", key)
	if err != nil {
		return err
	}
	if exists && old.Pending && old.Priority > priority {
		return nil
	}
	if !exists && tx.Bucket([]byte("attention")).Stats().KeyN >= s.limits.Attention {
		// Evict only idle work or a less important pending request. Running
		// leases stay valid and capture never waits for the semantic worker.
		var victim string
		lowest := priority
		c := tx.Bucket([]byte("attention")).Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var candidate Attention
			if err := json.Unmarshal(v, &candidate); err != nil {
				return err
			}
			if candidate.LeaseUntil.After(now) {
				continue
			}
			if !candidate.Pending {
				victim = string(k)
				break
			}
			if candidate.Priority < lowest {
				lowest = candidate.Priority
				victim = string(k)
			}
		}
		if victim == "" {
			return s.event(tx, Event{Kind: "attention_dropped", At: now, Channel: state.Observation.Channel, ObservationID: state.Observation.ID, Detail: reason})
		}
		if err := tx.Bucket([]byte("attention")).Delete([]byte(victim)); err != nil {
			return err
		}
		if err := s.event(tx, Event{Kind: "attention_evicted", At: now, Channel: state.Observation.Channel, Detail: victim}); err != nil {
			return err
		}
	}
	job := Attention{Channel: state.Observation.Channel, ObservationID: state.Observation.ID, Reason: reason, Priority: priority, RequestedAt: now, Pending: true, LastCompletedAt: old.LastCompletedAt}
	if old.Pending {
		job.RequestedAt = old.RequestedAt
	}
	// An updated observation invalidates a running worker's lease. Its output
	// remains historical evidence and cannot acknowledge the newer request.
	return put(tx, "attention", key, job)
}

func (s *Store) ClaimAttention(now time.Time, leaseDuration time.Duration) (*Attention, error) {
	return s.ClaimAttentionFor(now, leaseDuration, nil)
}

// ClaimAttentionFor lets a specialized worker claim only channels it can
// interpret. Unmatched jobs remain available to the general reasoning worker.
func (s *Store) ClaimAttentionFor(now time.Time, leaseDuration time.Duration, channel *Channel) (*Attention, error) {
	if channel != nil {
		if err := channel.validate(); err != nil {
			return nil, err
		}
	}
	if leaseDuration < time.Second || leaseDuration > 5*time.Minute {
		return nil, errors.New("attention lease must be 1 second to 5 minutes")
	}
	var selected *Attention
	err := s.db.Update(func(tx *bolt.Tx) error {
		c := tx.Bucket([]byte("attention")).Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var job Attention
			if err := json.Unmarshal(v, &job); err != nil {
				return err
			}
			if !job.Pending || job.LeaseUntil.After(now) {
				continue
			}
			if channel != nil && job.Channel != *channel {
				continue
			}
			if selected == nil || job.Priority > selected.Priority || job.Priority == selected.Priority && job.RequestedAt.Before(selected.RequestedAt) {
				selected = &job
			}
		}
		if selected == nil {
			return nil
		}
		var token [16]byte
		if _, err := rand.Read(token[:]); err != nil {
			return err
		}
		selected.Lease = hex.EncodeToString(token[:])
		selected.LeaseUntil = now.Add(leaseDuration)
		return put(tx, "attention", selected.Channel.Key(), selected)
	})
	return selected, err
}

func (s *Store) CompleteAttention(channel Channel, lease string, now time.Time) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		job, ok, err := get[Attention](tx, "attention", channel.Key())
		if err != nil {
			return err
		}
		if !ok || lease == "" || job.Lease != lease || !job.LeaseUntil.After(now) {
			return errors.New("attention lease expired or superseded")
		}
		job.Pending = false
		job.Lease = ""
		job.LeaseUntil = time.Time{}
		job.LastCompletedAt = now
		if err := put(tx, "attention", channel.Key(), job); err != nil {
			return err
		}
		state, ok, err := get[State](tx, "states", channel.Key())
		if err != nil {
			return err
		}
		if ok {
			state.LastCheckedAt = now
			return put(tx, "states", channel.Key(), state)
		}
		return nil
	})
}
