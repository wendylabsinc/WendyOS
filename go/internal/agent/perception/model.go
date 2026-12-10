// Package perception maintains evidence-backed state from camera, audio and
// equipment observations. Raw media remains in Wendy Data; this package stores
// bounded derived state and never turns a missing sample into an empty scene.
package perception

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

const ObservationSchema = "wendy.perception.v1.Observation"

type Value struct {
	Number *float64 `json:"number,omitempty"`
	Bool   *bool    `json:"bool,omitempty"`
	Text   *string  `json:"text,omitempty"`
}

func Number(v float64) Value { return Value{Number: &v} }
func Boolean(v bool) Value   { return Value{Bool: &v} }
func Text(v string) Value    { return Value{Text: &v} }

func (v Value) validate() error {
	n := 0
	if v.Number != nil {
		n++
		if math.IsNaN(*v.Number) || math.IsInf(*v.Number, 0) || math.Abs(*v.Number) > 1e100 {
			return errors.New("measurement must be finite and within ±1e100")
		}
	}
	if v.Bool != nil {
		n++
	}
	if v.Text != nil {
		n++
		if len(*v.Text) > 8192 {
			return errors.New("text exceeds 8192 bytes")
		}
	}
	if n != 1 {
		return errors.New("value requires exactly one of number, bool or text")
	}
	return nil
}

// Channel includes the source and origin. Two cameras can disagree, and replay
// or simulation must never replace a physical sensor's current state.
type Channel struct {
	Source   string `json:"source"`
	Entity   string `json:"entity"`
	Property string `json:"property"`
	Origin   string `json:"origin"`
}

func (c Channel) Key() string {
	b, _ := json.Marshal(c)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (c Channel) validate() error {
	for _, s := range []string{c.Source, c.Entity, c.Property} {
		if len(s) == 0 || len(s) > 256 || strings.TrimSpace(s) != s || strings.ContainsAny(s, "\x00\r\n") {
			return errors.New("source, entity and property require 1..256 non-control bytes")
		}
	}
	switch c.Origin {
	case "measured", "inferred", "replayed", "simulated", "authored":
		return nil
	default:
		return errors.New("origin must be measured, inferred, replayed, simulated or authored")
	}
}

type Evidence struct {
	SourceID string `json:"source_id"`
	// Origin describes the leaf input, separately from the model's output.
	Origin   string `json:"origin,omitempty"`
	SampleID uint64 `json:"sample_id,omitempty"`
	RecordID string `json:"record_id,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
	// Retained is set only after storage acknowledges the corresponding bytes.
	Retained bool `json:"retained"`
}

type Observation struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
	Channel
	Value Value  `json:"value"`
	Unit  string `json:"unit,omitempty"`
	// At is acquisition time, not the time a queued model result arrives.
	At           time.Time `json:"at"`
	ClockDomain  string    `json:"clock_domain"`
	ClockErrorMS *float64  `json:"clock_error_ms,omitempty"`
	Epoch        string    `json:"epoch"`
	Sequence     uint64    `json:"sequence"`
	ValidForMS   int64     `json:"valid_for_ms"`
	Quality      string    `json:"quality"`
	Model        string    `json:"model,omitempty"`
	ModelVersion string    `json:"model_version,omitempty"`
	// Uncertain preserves an unverified model hypothesis. It is not a
	// calibrated probability and cannot enroll a normal-operation baseline.
	Uncertain bool `json:"uncertain,omitempty"`
	// MediaTimeMS is the source presentation offset for replayed media. At
	// remains the presentation time in this replay session, never live capture.
	MediaTimeMS *float64   `json:"media_time_ms,omitempty"`
	Evidence    []Evidence `json:"evidence,omitempty"`
	// Context separates, for example, an appliance's off and cooling baselines.
	Context string `json:"context,omitempty"`
	// Learning requires explicitly accepted normal data. An anomaly never
	// silently becomes normal merely because it persists.
	LearnNormal bool `json:"learn_normal,omitempty"`
}

func (o Observation) Validate() error {
	if err := o.Channel.validate(); err != nil {
		return err
	}
	if err := o.Value.validate(); err != nil {
		return err
	}
	if o.Version != 1 || o.ID == "" || len(o.ID) > 256 || o.Epoch == "" || len(o.Epoch) > 256 || o.Sequence == 0 {
		return errors.New("observation requires version 1, ID, epoch and positive sequence")
	}
	if o.At.IsZero() || o.ClockDomain == "" || len(o.ClockDomain) > 256 {
		return errors.New("observation requires acquisition time and clock domain")
	}
	if o.ValidForMS < 1 || o.ValidForMS > int64((24*time.Hour)/time.Millisecond) {
		return errors.New("valid_for_ms must be between 1 ms and 24 hours")
	}
	if o.ClockErrorMS != nil && (math.IsNaN(*o.ClockErrorMS) || math.IsInf(*o.ClockErrorMS, 0) || *o.ClockErrorMS < 0 || *o.ClockErrorMS > 86400000) {
		return errors.New("clock error must be finite and between 0 and 24 hours")
	}
	if o.MediaTimeMS != nil && (o.Origin != "replayed" || math.IsNaN(*o.MediaTimeMS) || math.IsInf(*o.MediaTimeMS, 0) || *o.MediaTimeMS < 0) {
		return errors.New("media_time_ms requires a finite nonnegative replay offset")
	}
	if len(o.Unit) > 64 || len(o.Context) > 256 || len(o.Model) > 256 || len(o.ModelVersion) > 256 || len(o.Evidence) > 32 {
		return errors.New("observation metadata exceeds limits")
	}
	if o.Origin == "inferred" && (o.Model == "" || o.ModelVersion == "" || len(o.Evidence) == 0) {
		return errors.New("inferred observations require a versioned model and input evidence")
	}
	if o.Uncertain && o.LearnNormal {
		return errors.New("uncertain model output cannot teach a normal baseline")
	}
	for _, e := range o.Evidence {
		if e.Origin != "" && e.Origin != "measured" && e.Origin != "replayed" && e.Origin != "simulated" {
			return errors.New("evidence origin must name a measured, replayed or simulated leaf")
		}
		if e.SourceID == "" || len(e.SourceID) > 256 || len(e.RecordID) > 256 || e.SampleID == 0 && e.RecordID == "" {
			return errors.New("evidence requires a source and sample or record ID")
		}
		if e.SHA256 != "" {
			b, err := hex.DecodeString(e.SHA256)
			if err != nil || len(b) != 32 {
				return errors.New("invalid evidence SHA-256")
			}
		}
	}
	switch o.Quality {
	case "good", "degraded", "unavailable":
		return nil
	default:
		return errors.New("quality must be good, degraded or unavailable")
	}
}

type Policy struct {
	Channel          Channel `json:"channel"`
	Tolerance        float64 `json:"tolerance"`
	CheckEveryMS     int64   `json:"check_every_ms"`
	MinNormalSamples uint64  `json:"min_normal_samples"`
	AnomalySigma     float64 `json:"anomaly_sigma"`
}

func (p Policy) Validate() error {
	if err := p.Channel.validate(); err != nil {
		return err
	}
	if math.IsNaN(p.Tolerance) || math.IsInf(p.Tolerance, 0) || p.Tolerance < 0 || p.CheckEveryMS < 100 || p.CheckEveryMS > 86400000 || p.MinNormalSamples < 2 || p.MinNormalSamples > 100000 || p.AnomalySigma < 1 || math.IsNaN(p.AnomalySigma) || math.IsInf(p.AnomalySigma, 0) {
		return errors.New("invalid tolerance, periodic check or learning policy")
	}
	return nil
}

func defaultPolicy(c Channel) Policy {
	return Policy{Channel: c, CheckEveryMS: 60000, MinNormalSamples: 30, AnomalySigma: 4}
}

type State struct {
	Observation     Observation `json:"observation"`
	ReceivedAt      time.Time   `json:"received_at"`
	Status          string      `json:"status"`
	StableSince     time.Time   `json:"stable_since"`
	StableSamples   uint64      `json:"stable_samples"`
	StableReference Value       `json:"stable_reference"`
	Min             *float64    `json:"min,omitempty"`
	Max             *float64    `json:"max,omitempty"`
	LastGapAt       time.Time   `json:"last_gap_at,omitempty"`
	Changes         uint64      `json:"changes"`
	Anomaly         bool        `json:"anomaly"`
	AnomalyScore    *float64    `json:"anomaly_score,omitempty"`
	LastCheckedAt   time.Time   `json:"last_checked_at,omitempty"`
}

func (s State) Fresh(now time.Time) bool {
	if s.Observation.ClockErrorMS == nil || s.Observation.Uncertain {
		return false
	}
	age := now.Sub(s.Observation.At) + time.Duration(*s.Observation.ClockErrorMS*float64(time.Millisecond))
	return s.Observation.Quality == "good" && !now.Before(s.Observation.At) && age <= time.Duration(s.Observation.ValidForMS)*time.Millisecond
}

type Event struct {
	Sequence      uint64    `json:"sequence"`
	Kind          string    `json:"kind"`
	At            time.Time `json:"at"`
	Channel       Channel   `json:"channel"`
	ObservationID string    `json:"observation_id,omitempty"`
	PreviousID    string    `json:"previous_id,omitempty"`
	Detail        string    `json:"detail,omitempty"`
}

type Baseline struct {
	Revision uint64  `json:"revision"`
	Count    uint64  `json:"count"`
	Mean     float64 `json:"mean"`
	M2       float64 `json:"m2"`
}

func (b Baseline) Score(v, floor float64) float64 {
	if b.Count < 2 {
		return 0
	}
	scale := math.Max(math.Sqrt(math.Max(0, b.M2/float64(b.Count-1))), floor)
	if scale == 0 {
		if v == b.Mean {
			return 0
		}
		return math.MaxFloat64
	}
	return math.Min(math.Abs(v-b.Mean)/scale, math.MaxFloat64)
}

func same(a, b Value, tolerance float64) bool {
	if a.Number != nil && b.Number != nil {
		return math.Abs(*a.Number-*b.Number) <= tolerance
	}
	if a.Bool != nil && b.Bool != nil {
		return *a.Bool == *b.Bool
	}
	if a.Text != nil && b.Text != nil {
		return *a.Text == *b.Text
	}
	return false
}

func encode(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encoding perception state: %w", err)
	}
	return b, nil
}
