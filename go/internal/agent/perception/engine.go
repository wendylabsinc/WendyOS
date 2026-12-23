package perception

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"time"

	bolt "go.etcd.io/bbolt"
)

type Result struct {
	Disposition string `json:"disposition"`
	State       *State `json:"state,omitempty"`
}

// Ingest commits the observation, deduplication marker, state, baseline and
// attention request in one fsynced transaction. Callers must separately retain
// media and measurements in Wendy Data before marking their evidence retained.
func (s *Store) Ingest(o Observation, now time.Time) (Result, error) {
	if err := o.Validate(); err != nil {
		return Result{}, err
	}
	if now.IsZero() || o.At.After(now.Add(time.Second)) {
		return Result{}, errors.New("observation acquisition time is in the future")
	}
	raw, err := encode(o)
	if err != nil {
		return Result{}, err
	}
	if len(raw) > 32768 {
		return Result{}, errors.New("observation exceeds 32 KiB")
	}
	hashBytes := sha256.Sum256(raw)
	hash := hex.EncodeToString(hashBytes[:])
	result := Result{}
	err = s.db.Update(func(tx *bolt.Tx) error {
		now = s.evaluationTime(now)
		prior := tx.Bucket([]byte("ids")).Get([]byte(observationIdentity(o)))
		if prior != nil {
			if string(prior) != hash {
				return ErrConflict
			}
			result.Disposition = "duplicate"
			return nil
		}
		previous, exists, err := get[State](tx, "states", o.Channel.Key())
		if err != nil {
			return err
		}
		if !exists && tx.Bucket([]byte("states")).Stats().KeyN >= s.limits.Channels {
			return ErrCapacity
		}
		p, err := policy(tx, o.Channel)
		if err != nil {
			return err
		}
		if err := s.retain(tx, o, now, hash); err != nil {
			return err
		}
		if exists && (o.At.Before(previous.Observation.At) || o.Epoch == previous.Observation.Epoch && o.Sequence <= previous.Observation.Sequence || o.Epoch != previous.Observation.Epoch && !o.At.After(previous.Observation.At)) {
			result.Disposition = "historical"
			if err := s.rememberHistorical(tx, o, now); err != nil {
				return err
			}
			return s.event(tx, Event{Kind: "late_observation", At: now, Channel: o.Channel, ObservationID: o.ID, PreviousID: previous.Observation.ID})
		}
		state := State{Observation: o, ReceivedAt: now, StableSince: o.At, StableSamples: 1, StableReference: o.Value}
		state.Status = stateStatus(state, now)
		if o.Value.Number != nil {
			lo, hi := *o.Value.Number, *o.Value.Number
			state.Min, state.Max = &lo, &hi
		}
		kind := "first_observation"
		if exists {
			state.Changes = previous.Changes
			state.LastCheckedAt = previous.LastCheckedAt
			state.LastGapAt = previous.LastGapAt
			continuous := previous.Fresh(o.At) && state.Fresh(o.At) && o.Epoch == previous.Observation.Epoch && o.ClockDomain == previous.Observation.ClockDomain && o.Unit == previous.Observation.Unit
			if !continuous {
				state.LastGapAt = o.At
				kind = "coverage_gap"
			} else if same(previous.StableReference, o.Value, p.Tolerance) {
				state.StableSince = previous.StableSince
				state.StableReference = previous.StableReference
				state.StableSamples = previous.StableSamples + 1
				kind = "unchanged"
				if state.Min != nil && previous.Min != nil && previous.Max != nil {
					*state.Min = math.Min(*state.Min, *previous.Min)
					*state.Max = math.Max(*state.Max, *previous.Max)
				}
			} else {
				state.Changes++
				kind = "changed"
			}
		}
		if o.Quality != "good" {
			kind = o.Quality
			state.LastGapAt = o.At
			state.StableSamples = 0
		}
		if o.Value.Number != nil && state.Fresh(now) {
			baseline, ok, err := get[Baseline](tx, "baselines", baselineKey(o))
			if err != nil {
				return err
			}
			if baseline.Count >= p.MinNormalSamples {
				score := baseline.Score(*o.Value.Number, p.Tolerance)
				state.AnomalyScore = &score
				state.Anomaly = score >= p.AnomalySigma
			}
			if o.LearnNormal && baseline.Count < 100000 {
				// Explicitly accepted samples can correct a baseline. Automatic
				// observations, including persistent anomalies, cannot train it.
				if !ok && tx.Bucket([]byte("baselines")).Stats().KeyN >= s.limits.Channels {
					return ErrCapacity
				}
				baseline.Count++
				baseline.Revision++
				delta := *o.Value.Number - baseline.Mean
				baseline.Mean += delta / float64(baseline.Count)
				baseline.M2 += delta * (*o.Value.Number - baseline.Mean)
				if err := put(tx, "baselines", baselineKey(o), baseline); err != nil {
					return err
				}
			}
		}
		if err := put(tx, "states", o.Channel.Key(), state); err != nil {
			return err
		}
		if err := s.remember(tx, state, kind, now); err != nil {
			return err
		}
		previousID := ""
		if exists {
			previousID = previous.Observation.ID
		}
		if err := s.event(tx, Event{Kind: kind, At: o.At, Channel: o.Channel, ObservationID: o.ID, PreviousID: previousID}); err != nil {
			return err
		}
		if state.Anomaly && (!exists || !previous.Anomaly) {
			if err := s.event(tx, Event{Kind: "anomaly", At: o.At, Channel: o.Channel, ObservationID: o.ID}); err != nil {
				return err
			}
			if err := s.attend(tx, state, "anomaly", 80, now); err != nil {
				return err
			}
		} else if state.Fresh(now) && (kind == "first_observation" || kind == "changed" || kind == "coverage_gap") {
			if err := s.attend(tx, state, kind, 50, now); err != nil {
				return err
			}
		}
		if err := s.evaluateRules(tx, now); err != nil {
			return err
		}
		result.Disposition = "committed"
		result.State = &state
		return s.evaluateNotifications(tx, now)
	})
	if err != nil {
		return Result{}, err
	}
	return result, nil
}

// Tick expires state and schedules quiet scenes for periodic inspection even
// when no camera motion or sensor change triggers an observation.
func (s *Store) Tick(now time.Time) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		now = s.evaluationTime(now)
		b := tx.Bucket([]byte("states"))
		c := b.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var state State
			if err := json.Unmarshal(v, &state); err != nil {
				return err
			}
			status := stateStatus(state, now)
			if status != state.Status {
				state.Status = status
				if err := put(tx, "states", string(k), state); err != nil {
					return err
				}
				if err := s.event(tx, Event{Kind: status, At: now, Channel: state.Observation.Channel, ObservationID: state.Observation.ID}); err != nil {
					return err
				}
				if status != "observed" {
					if err := s.closeTimeline(tx, state.Observation.Channel, status, now); err != nil {
						return err
					}
					if err := s.attend(tx, state, "source_check", 70, now); err != nil {
						return err
					}
				}
			}
			p, err := policy(tx, state.Observation.Channel)
			if err != nil {
				return err
			}
			job, ok, err := get[Attention](tx, "attention", string(k))
			if err != nil {
				return err
			}
			if (!ok || !job.Pending) && (state.LastCheckedAt.IsZero() || now.Sub(state.LastCheckedAt) >= time.Duration(p.CheckEveryMS)*time.Millisecond) {
				reason, priority := "periodic_check", 10
				if status != "observed" {
					reason, priority = "source_check", 70
				}
				if err := s.attend(tx, state, reason, priority, now); err != nil {
					return err
				}
			}
		}
		if err := s.pruneTimeline(tx, now); err != nil {
			return err
		}
		if err := s.pruneMedia(tx, now); err != nil {
			return err
		}
		if err := s.evaluateRules(tx, now); err != nil {
			return err
		}
		return s.evaluateNotifications(tx, now)
	})
}
