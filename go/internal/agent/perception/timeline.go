package perception

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

const TimelineSchema = "wendy.perception.v1.TimelineEntry"

type MemoryConfig struct {
	RetentionDays   int   `json:"retention_days"`
	MaxEntries      int   `json:"max_entries"`
	MaxBytes        int64 `json:"max_bytes"`
	SegmentMS       int64 `json:"segment_ms"`
	MediaMaxBytes   int64 `json:"media_max_bytes"`
	StagingMaxBytes int64 `json:"staging_max_bytes"`
}

func DefaultMemoryConfig() MemoryConfig {
	return MemoryConfig{RetentionDays: 30, MaxEntries: 50000, MaxBytes: 128 << 20, SegmentMS: 300000, MediaMaxBytes: 256 << 20, StagingMaxBytes: 64 << 20}
}

func (c MemoryConfig) Validate() error {
	if c.RetentionDays < 1 || c.RetentionDays > 365 || c.MaxEntries < 10 || c.MaxEntries > 100000 || c.MaxBytes < 1<<20 || c.MaxBytes > 1<<30 || c.SegmentMS < 1000 || c.SegmentMS > 3600000 {
		return errors.New("invalid timeline retention or capacity")
	}
	if c.MediaMaxBytes < 1<<20 || c.MediaMaxBytes > 1<<30 || c.StagingMaxBytes < 1<<20 || c.StagingMaxBytes > 256<<20 {
		return errors.New("invalid media archive capacity")
	}
	return nil
}

// ConfigureMemory is called before starting the API and source workers.
func (s *Store) ConfigureMemory(c MemoryConfig) error {
	if err := c.Validate(); err != nil {
		return err
	}
	s.memory = c
	return nil
}

// TimelineEntry is a bounded group of measurements from one channel. It does
// not assert occupancy between samples, causation, or absence of unobserved
// activity. Intermediate changes beyond Examples are counted, not invented.
type TimelineEntry struct {
	Version        int               `json:"version"`
	ID             string            `json:"id"`
	Channel        Channel           `json:"channel"`
	First          Observation       `json:"first"`
	Last           Observation       `json:"last"`
	Examples       []Observation     `json:"change_examples,omitempty"`
	Samples        uint64            `json:"samples"`
	Changes        uint64            `json:"changes"`
	Anomalies      uint64            `json:"anomalies"`
	Min            *float64          `json:"min,omitempty"`
	Max            *float64          `json:"max,omitempty"`
	StartReason    string            `json:"start_reason"`
	CloseReason    string            `json:"close_reason,omitempty"`
	CapturedStatus string            `json:"captured_status"`
	Closed         bool              `json:"closed"`
	Revision       uint64            `json:"revision"`
	UpdatedAt      time.Time         `json:"updated_at"`
	CreatedAt      time.Time         `json:"created_at"`
	Finding        *ExpectationState `json:"finding,omitempty"`
	EventAt        *time.Time        `json:"event_at,omitempty"`
}

func (entry TimelineEntry) Span() (time.Time, time.Time) {
	if entry.EventAt != nil {
		return *entry.EventAt, *entry.EventAt
	}
	return entry.First.At, entry.Last.At
}

func (s *Store) rememberHistorical(tx *bolt.Tx, o Observation, now time.Time) error {
	return s.rememberStandalone(tx, TimelineEntry{Channel: o.Channel, First: o, Last: o, StartReason: "late_observation", CloseReason: "historical_input", CapturedStatus: stateStatus(State{Observation: o}, now)}, now)
}

func (s *Store) rememberFinding(tx *bolt.Tx, state ExpectationState, target State, now time.Time) error {
	return s.rememberStandalone(tx, TimelineEntry{Channel: state.Rule.Target, First: target.Observation, Last: target.Observation, StartReason: "expectation_" + state.Status, CloseReason: "finding", Finding: &state, EventAt: &now, CapturedStatus: stateStatus(target, now)}, now)
}

func (s *Store) rememberStandalone(tx *bolt.Tx, entry TimelineEntry, now time.Time) error {
	n, err := tx.Bucket([]byte("timeline")).NextSequence()
	if err != nil {
		return err
	}
	entry.Version, entry.ID, entry.Closed, entry.Revision, entry.Samples = 1, fmt.Sprintf("t%s-%020d", s.memoryID, n), true, 1, 1
	entry.CreatedAt, entry.UpdatedAt = now, now
	if err := s.putTimeline(tx, entry); err != nil {
		return err
	}
	if err := s.pinTimeline(tx, entry, now); err != nil {
		return err
	}
	return s.pruneTimeline(tx, now)
}

type TimelineQuery struct {
	Entity   string    `json:"entity,omitempty"`
	Source   string    `json:"source,omitempty"`
	Property string    `json:"property,omitempty"`
	Origin   string    `json:"origin,omitempty"`
	From     time.Time `json:"from"`
	Until    time.Time `json:"until"`
	After    string    `json:"after,omitempty"`
	Limit    int       `json:"limit"`
}

type TimelinePage struct {
	Entries         []TimelineEntry `json:"entries"`
	Next            string          `json:"next,omitempty"`
	More            bool            `json:"more"`
	Evicted         uint64          `json:"evicted_entries"`
	MemoryStartedAt time.Time       `json:"memory_started_at"`
	RetentionDays   int             `json:"retention_days"`
	Coverage        string          `json:"coverage"`
	Scanned         int             `json:"scanned"`
}

const timelineTimeFormat = "20060102T150405.000000000Z"

func timelineTimeKey(entry TimelineEntry) []byte {
	from, _ := entry.Span()
	key, _ := timelineKey(entry.ID)
	return append([]byte(from.UTC().Format(timelineTimeFormat)), key...)
}

func (q TimelineQuery) signature() string {
	q.After = ""
	q.Limit = 0
	q.From = q.From.UTC()
	q.Until = q.Until.UTC()
	if q.Origin == "" {
		q.Origin = "physical"
	}
	raw, _ := json.Marshal(q)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func (q TimelineQuery) cursor(memoryID string, key []byte) string {
	return memoryID + "." + q.signature() + "." + base64.RawURLEncoding.EncodeToString(key)
}

func (q TimelineQuery) cursorKey() (string, []byte, error) {
	parts := strings.Split(q.After, ".")
	if len(parts) != 3 || len(parts[0]) != 32 || parts[1] != q.signature() {
		return "", nil, errors.New("timeline cursor does not match this query")
	}
	if raw, err := hex.DecodeString(parts[0]); err != nil || len(raw) != 16 {
		return "", nil, errors.New("invalid timeline cursor")
	}
	key, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(key) != 34 {
		return "", nil, errors.New("invalid timeline cursor")
	}
	if _, err := time.Parse(timelineTimeFormat, string(key[:26])); err != nil {
		return "", nil, errors.New("invalid timeline cursor time")
	}
	return parts[0], key, nil
}

func timelineKey(id string) ([]byte, error) {
	if len(id) != 54 || id[0] != 't' || id[33] != '-' {
		return nil, errors.New("invalid timeline ID")
	}
	if raw, err := hex.DecodeString(id[1:33]); err != nil || len(raw) != 16 {
		return nil, errors.New("invalid timeline ID")
	}
	n, err := strconv.ParseUint(id[34:], 10, 64)
	if err != nil || n == 0 {
		return nil, errors.New("invalid timeline ID")
	}
	return sequenceKey(n), nil
}

func memoryCounter(tx *bolt.Tx, name string) uint64 {
	b := tx.Bucket([]byte("meta")).Get([]byte(name))
	if len(b) == 8 {
		return binary.BigEndian.Uint64(b)
	}
	return 0
}

func putMemoryCounter(tx *bolt.Tx, name string, n uint64) error {
	return tx.Bucket([]byte("meta")).Put([]byte(name), sequenceKey(n))
}

func (s *Store) putTimeline(tx *bolt.Tx, entry TimelineEntry) error {
	key, err := timelineKey(entry.ID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	b := tx.Bucket([]byte("timeline"))
	old := b.Get(key)
	used := memoryCounter(tx, "timeline_bytes")
	if uint64(len(old)) > used {
		return errors.New("timeline accounting is inconsistent")
	}
	used = used - uint64(len(old)) + uint64(len(raw))
	if old == nil {
		if tx.Bucket([]byte("meta")).Get([]byte("memory_started_at")) == nil {
			if err := put(tx, "meta", "memory_started_at", entry.CreatedAt); err != nil {
				return err
			}
		}
		if err := putMemoryCounter(tx, "timeline_count", memoryCounter(tx, "timeline_count")+1); err != nil {
			return err
		}
		if err := tx.Bucket([]byte("timeline_time")).Put(timelineTimeKey(entry), key); err != nil {
			return err
		}
	}
	if err := b.Put(key, raw); err != nil {
		return err
	}
	return putMemoryCounter(tx, "timeline_bytes", used)
}

func (s *Store) remember(tx *bolt.Tx, state State, kind string, now time.Time) error {
	o := state.Observation
	active := tx.Bucket([]byte("timeline_active"))
	channel := o.Channel.Key()
	var entry TimelineEntry
	if key := active.Get([]byte(channel)); key != nil {
		if raw := tx.Bucket([]byte("timeline")).Get(key); raw != nil {
			if err := json.Unmarshal(raw, &entry); err != nil {
				return err
			}
		}
	}
	newSegment := entry.ID == "" || entry.Closed || o.At.Sub(entry.First.At) >= time.Duration(s.memory.SegmentMS)*time.Millisecond || o.Epoch != entry.Last.Epoch || o.ClockDomain != entry.Last.ClockDomain || o.Unit != entry.Last.Unit || o.Context != entry.Last.Context || o.ModelVersion != entry.Last.ModelVersion || o.Model != entry.Last.Model || o.Quality != entry.Last.Quality || o.Uncertain != entry.Last.Uncertain || (o.ClockErrorMS == nil) != (entry.Last.ClockErrorMS == nil) || o.At.Sub(entry.Last.At) > time.Duration(entry.Last.ValidForMS)*time.Millisecond
	if newSegment {
		if entry.ID != "" && !entry.Closed {
			entry.Closed = true
			entry.CloseReason = kind
			entry.Revision++
			entry.UpdatedAt = now
			if err := s.putTimeline(tx, entry); err != nil {
				return err
			}
			if err := s.pinEvidence(tx, entry.Last.Evidence, now); err != nil {
				return err
			}
		}
		n, err := tx.Bucket([]byte("timeline")).NextSequence()
		if err != nil {
			return err
		}
		entry = TimelineEntry{Version: 1, ID: fmt.Sprintf("t%s-%020d", s.memoryID, n), Channel: o.Channel, First: o, StartReason: kind, CreatedAt: now}
		if err := s.pinEvidence(tx, o.Evidence, now); err != nil {
			return err
		}
		if err := active.Put([]byte(channel), sequenceKey(n)); err != nil {
			return err
		}
	}
	entry.Last = o
	entry.Samples++
	entry.Revision++
	entry.UpdatedAt = now
	entry.CapturedStatus = stateStatus(state, o.At)
	if kind == "changed" {
		entry.Changes++
		if len(entry.Examples) < 4 {
			entry.Examples = append(entry.Examples, o)
			if err := s.pinEvidence(tx, o.Evidence, now); err != nil {
				return err
			}
		}
	}
	if state.Anomaly {
		entry.Anomalies++
	}
	if o.Value.Number != nil {
		if entry.Min == nil {
			lo, hi := *o.Value.Number, *o.Value.Number
			entry.Min, entry.Max = &lo, &hi
		} else {
			*entry.Min = math.Min(*entry.Min, *o.Value.Number)
			*entry.Max = math.Max(*entry.Max, *o.Value.Number)
		}
	}
	if err := s.putTimeline(tx, entry); err != nil {
		return err
	}
	return s.pruneTimeline(tx, now)
}

func (s *Store) closeTimeline(tx *bolt.Tx, channel Channel, reason string, now time.Time) error {
	key := tx.Bucket([]byte("timeline_active")).Get([]byte(channel.Key()))
	if key == nil {
		return nil
	}
	raw := tx.Bucket([]byte("timeline")).Get(key)
	if raw == nil {
		return nil
	}
	var entry TimelineEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return err
	}
	if entry.Closed {
		return nil
	}
	entry.Closed = true
	entry.CloseReason = reason
	entry.Revision++
	entry.UpdatedAt = now
	if err := s.putTimeline(tx, entry); err != nil {
		return err
	}
	return s.pinEvidence(tx, entry.Last.Evidence, now)
}

func (s *Store) pruneTimeline(tx *bolt.Tx, now time.Time) error {
	b := tx.Bucket([]byte("timeline"))
	cutoff := now.Add(-time.Duration(s.memory.RetentionDays) * 24 * time.Hour)
	for {
		key, raw := b.Cursor().First()
		if key == nil {
			return nil
		}
		var entry TimelineEntry
		if err := json.Unmarshal(raw, &entry); err != nil {
			return err
		}
		used := memoryCounter(tx, "timeline_bytes")
		if memoryCounter(tx, "timeline_count") <= uint64(s.memory.MaxEntries) && used <= uint64(s.memory.MaxBytes) && !entry.CreatedAt.Before(cutoff) {
			return nil
		}
		active := tx.Bucket([]byte("timeline_active"))
		if string(active.Get([]byte(entry.Channel.Key()))) == string(key) {
			if err := active.Delete([]byte(entry.Channel.Key())); err != nil {
				return err
			}
		}
		mark, _, err := get[exportMark](tx, "timeline_exports", string(key))
		if err != nil {
			return err
		}
		if mark.Revision < entry.Revision {
			if err := putMemoryCounter(tx, "timeline_unexported_evicted", memoryCounter(tx, "timeline_unexported_evicted")+1); err != nil {
				return err
			}
		}
		if err := tx.Bucket([]byte("timeline_exports")).Delete(key); err != nil {
			return err
		}
		if err := tx.Bucket([]byte("timeline_time")).Delete(timelineTimeKey(entry)); err != nil {
			return err
		}
		if err := b.Delete(key); err != nil {
			return err
		}
		if err := putMemoryCounter(tx, "timeline_count", memoryCounter(tx, "timeline_count")-1); err != nil {
			return err
		}
		if err := putMemoryCounter(tx, "timeline_bytes", used-uint64(len(raw))); err != nil {
			return err
		}
		if err := putMemoryCounter(tx, "timeline_evicted", memoryCounter(tx, "timeline_evicted")+1); err != nil {
			return err
		}
	}
}

func timelineOriginMatches(want, got string) bool {
	if want == "" || want == "physical" {
		return got == "measured" || got == "inferred"
	}
	return want == got
}

func (q TimelineQuery) Validate() error {
	if q.From.IsZero() || q.Until.IsZero() || q.Until.Before(q.From) || q.Until.Sub(q.From) > 31*24*time.Hour || q.Limit < 1 || q.Limit > 100 {
		return errors.New("timeline requires an ordered range of at most 31 days and a limit of 1..100")
	}
	for _, v := range []string{q.Entity, q.Source, q.Property} {
		if len(v) > 256 {
			return errors.New("timeline filter exceeds 256 bytes")
		}
	}
	switch q.Origin {
	case "", "physical", "measured", "inferred", "replayed", "simulated", "authored":
	default:
		return errors.New("invalid timeline origin")
	}
	if q.After != "" {
		_, _, err := q.cursorKey()
		return err
	}
	return nil
}

func (s *Store) Timeline(q TimelineQuery) (TimelinePage, error) {
	page := TimelinePage{Entries: []TimelineEntry{}, RetentionDays: s.memory.RetentionDays, Coverage: "Sampled observations only. Empty or truncated results do not establish that nothing happened. Time ranges may intersect partial segments; inspect individual sample timestamps."}
	if err := q.Validate(); err != nil {
		return page, err
	}
	var after []byte
	if q.After != "" {
		memory, key, _ := q.cursorKey()
		if memory != s.memoryID {
			return page, errors.New("timeline cursor belongs to a different memory store")
		}
		after = key
	}
	err := s.db.View(func(tx *bolt.Tx) error {
		page.Evicted = memoryCounter(tx, "timeline_evicted")
		var err error
		page.MemoryStartedAt, _, err = get[time.Time](tx, "meta", "memory_started_at")
		if err != nil {
			return err
		}
		c := tx.Bucket([]byte("timeline_time")).Cursor()
		key, id := c.Seek([]byte(q.From.Add(-time.Hour).UTC().Format(timelineTimeFormat)))
		if q.After != "" {
			key, id = c.Seek(after)
			if key != nil && string(key) <= string(after) {
				key, id = c.Next()
			}
		}
		for ; key != nil; key, id = c.Next() {
			if page.Scanned >= 4096 || len(page.Entries) >= q.Limit {
				page.More = true
				break
			}
			var entry TimelineEntry
			raw := tx.Bucket([]byte("timeline")).Get(id)
			if err := json.Unmarshal(raw, &entry); err != nil {
				return err
			}
			from, until := entry.Span()
			if from.After(q.Until) {
				break
			}
			page.Scanned++
			page.Next = q.cursor(s.memoryID, key)
			if !timelineOriginMatches(q.Origin, entry.Channel.Origin) || q.Entity != "" && q.Entity != entry.Channel.Entity || q.Source != "" && q.Source != entry.Channel.Source || q.Property != "" && q.Property != entry.Channel.Property || until.Before(q.From) || from.After(q.Until) {
				continue
			}
			page.Entries = append(page.Entries, entry)
		}
		return nil
	})
	if !page.More {
		page.Next = ""
	}
	return page, err
}

func (s *Store) TimelineEntry(id string) (TimelineEntry, error) {
	var entry TimelineEntry
	key, err := timelineKey(id)
	if err != nil {
		return entry, err
	}
	err = s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket([]byte("timeline")).Get(key)
		if raw == nil {
			return errors.New("timeline entry expired or does not exist")
		}
		if err := json.Unmarshal(raw, &entry); err != nil {
			return err
		}
		if entry.ID != id {
			return errors.New("timeline ID belongs to a different memory store")
		}
		return nil
	})
	return entry, err
}
