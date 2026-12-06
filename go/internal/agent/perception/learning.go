package perception

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	bolt "go.etcd.io/bbolt"
)

// LearningRequest labels retained measurements, never model-generated text.
// A caller supplies the observed revision so concurrent feedback cannot silently
// change the baseline being approved. The last explicit update can be undone.
type LearningRequest struct {
	ID               string    `json:"id"`
	At               time.Time `json:"at"`
	Channel          Channel   `json:"channel"`
	Unit             string    `json:"unit"`
	Context          string    `json:"context"`
	ExpectedRevision uint64    `json:"expected_revision"`
	Action           string    `json:"action"`
	ObservationIDs   []string  `json:"observation_ids,omitempty"`
}

type learningReceipt struct {
	RequestSHA256 string   `json:"request_sha256"`
	ID            string   `json:"id"`
	Revision      uint64   `json:"revision"`
	Previous      Baseline `json:"previous"`
	AddedIDs      []string `json:"added_ids,omitempty"`
	CanUndo       bool     `json:"can_undo"`
}

func (r LearningRequest) record() (Observation, string, error) {
	if err := r.Channel.validate(); err != nil {
		return Observation{}, "", err
	}
	if r.ID == "" || len(r.ID) > 256 || r.At.IsZero() || len(r.Unit) > 64 || len(r.Context) > 256 || r.Channel.Origin == "authored" {
		return Observation{}, "", errors.New("learning requires a decision ID, time and measurement channel")
	}
	if r.Action != "normal" && r.Action != "undo" || r.Action == "normal" && (len(r.ObservationIDs) == 0 || len(r.ObservationIDs) > 32) || r.Action == "undo" && len(r.ObservationIDs) != 0 {
		return Observation{}, "", errors.New("normal requires 1..32 observation IDs; undo requires none")
	}
	seen := map[string]bool{}
	for _, id := range r.ObservationIDs {
		if id == "" || len(id) > 256 || seen[id] {
			return Observation{}, "", errors.New("learning observation IDs must be bounded and unique")
		}
		seen[id] = true
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return Observation{}, "", err
	}
	digest := sha256.Sum256(raw)
	zero := 0.0
	o := Observation{Version: 1, ID: r.ID, Channel: Channel{Source: "perception-learning", Entity: r.Channel.Key(), Property: "baseline_learning_request", Origin: "authored"},
		Value: Text(string(raw)), At: r.At, ClockDomain: "OPERATOR_UTC", ClockErrorMS: &zero, Epoch: "learning", Sequence: r.ExpectedRevision + 1, ValidForMS: 1, Quality: "good"}
	return o, hex.EncodeToString(digest[:]), o.Validate()
}

func (r LearningRequest) key() string {
	return baselineKey(Observation{Channel: r.Channel, Unit: r.Unit, Context: r.Context})
}

// learning validates in the same transaction that changes the baseline and
// marks samples used. A retry or a second decision cannot count a sample twice.
func (s *Store) learning(tx *bolt.Tx, r LearningRequest, hash string, apply bool) (Baseline, error) {
	current, exists, err := get[Baseline](tx, "baselines", r.key())
	if err != nil {
		return current, err
	}
	last, _, err := get[learningReceipt](tx, "learning", r.key())
	if err != nil {
		return current, err
	}
	if last.ID == r.ID {
		if last.RequestSHA256 != hash {
			return current, ErrConflict
		}
		return current, nil
	}
	if current.Revision != r.ExpectedRevision {
		return current, errors.New("baseline revision changed; read it before submitting feedback")
	}
	if !exists && tx.Bucket([]byte("baselines")).Stats().KeyN >= s.limits.Channels {
		return current, ErrCapacity
	}
	next := current
	receipt := learningReceipt{ID: r.ID, RequestSHA256: hash, Previous: current, CanUndo: r.Action == "normal"}
	wanted := map[string]bool{}
	ids := r.ObservationIDs
	if r.Action == "undo" {
		if !last.CanUndo || last.Revision != current.Revision {
			return current, errors.New("only the latest explicit learning update can be undone")
		}
		next = last.Previous
		ids = last.AddedIDs
	}
	for _, id := range ids {
		wanted[id] = true
	}
	b := tx.Bucket([]byte("observations"))
	c := b.Cursor()
	for k, v := c.First(); k != nil; k, v = c.Next() {
		var row retainedObservation
		if err := json.Unmarshal(v, &row); err != nil {
			return current, err
		}
		o := row.Observation
		if !wanted[o.ID] || o.Channel != r.Channel {
			continue
		}
		if r.Action == "normal" {
			if o.Unit != r.Unit || o.Context != r.Context || o.Value.Number == nil || o.Quality != "good" || o.Uncertain || o.ClockErrorMS == nil || o.LearnNormal || row.LearningID != "" {
				return current, errors.New("sample cannot teach this baseline, or was already learned")
			}
			if next.Count >= 100000 {
				return current, errors.New("baseline sample capacity reached")
			}
			next.Count++
			delta := *o.Value.Number - next.Mean
			next.Mean += delta / float64(next.Count)
			next.M2 += delta * (*o.Value.Number - next.Mean)
			row.LearningID = r.ID
		} else if row.LearningID == last.ID {
			row.LearningID = ""
		}
		delete(wanted, o.ID)
		if apply {
			raw, err := json.Marshal(row)
			if err != nil {
				return current, err
			}
			if err := b.Put(k, raw); err != nil {
				return current, err
			}
		}
	}
	if r.Action == "normal" && len(wanted) != 0 {
		return current, errors.New("learning sample is not in retained local history")
	}
	next.Revision = current.Revision + 1
	if !apply {
		return next, nil
	}
	receipt.Revision, receipt.AddedIDs = next.Revision, r.ObservationIDs
	if err := put(tx, "baselines", r.key(), next); err != nil {
		return current, err
	}
	if err := put(tx, "learning", r.key(), receipt); err != nil {
		return current, err
	}
	err = s.event(tx, Event{Kind: "baseline_" + r.Action, At: r.At, Channel: r.Channel, ObservationID: r.ID})
	return next, err
}

func (a *API) learn(w http.ResponseWriter, r *http.Request) {
	var request LearningRequest
	if err := decode(w, r, &request); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	intent, hash, err := request.record()
	if err != nil || request.At.After(a.Now().Add(time.Second)) {
		fail(w, http.StatusBadRequest, errors.New("invalid learning request or future decision time"))
		return
	}
	if err := a.Store.db.View(func(tx *bolt.Tx) error { _, e := a.Store.learning(tx, request, hash, false); return e }); err != nil {
		fail(w, http.StatusConflict, err)
		return
	}
	if a.Recorder == nil {
		fail(w, http.StatusServiceUnavailable, errors.New("Wendy Data recorder unavailable"))
		return
	}
	if _, err := a.Recorder.Record(r.Context(), intent); err != nil {
		a.recordingErrors.Add(1)
		fail(w, http.StatusServiceUnavailable, err)
		return
	}
	var result Baseline
	err = a.Store.db.Update(func(tx *bolt.Tx) error { var e error; result, e = a.Store.learning(tx, request, hash, true); return e })
	if err != nil {
		fail(w, http.StatusConflict, err)
		return
	}
	respond(w, http.StatusOK, result)
}

func (a *API) baseline(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	channel := Channel{Source: q.Get("source"), Entity: q.Get("entity"), Property: q.Get("property"), Origin: q.Get("origin")}
	if err := channel.validate(); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	key := baselineKey(Observation{Channel: channel, Unit: q.Get("unit"), Context: q.Get("context")})
	var baseline Baseline
	var receipt learningReceipt
	err := a.Store.db.View(func(tx *bolt.Tx) error {
		var e error
		baseline, _, e = get[Baseline](tx, "baselines", key)
		if e == nil {
			receipt, _, e = get[learningReceipt](tx, "learning", key)
		}
		return e
	})
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"baseline": baseline, "can_undo": receipt.CanUndo && receipt.Revision == baseline.Revision})
}
