package perception

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	bolt "go.etcd.io/bbolt"
)

var ErrConflict = errors.New("observation ID already has different contents")
var ErrCapacity = errors.New("perception store capacity reached")

var bucketNames = []string{"meta", "states", "policies", "observations", "ids", "events", "baselines", "attention", "rules", "expectations", "learning", "timeline", "timeline_active", "timeline_exports", "timeline_time", "media_blobs", "media_index", "media_staging", "media_pinned", "notification_rules", "incidents", "notifications"}

type Limits struct {
	Channels  int
	History   int
	Attention int
}

func DefaultLimits() Limits { return Limits{Channels: 4096, History: 10000, Attention: 128} }

type Store struct {
	db       *bolt.DB
	limits   Limits
	memory   MemoryConfig
	appID    string
	memoryID string
	clock    func() time.Time
}

// SetClock configures the service clock before starting workers. Evaluate only
// after obtaining the write transaction: an earlier scheduler/request timestamp
// can precede a concurrently committed observation and invent a source outage.
// Tests and offline replay retain explicit logical times when no clock is set.
func (s *Store) SetClock(clock func() time.Time) { s.clock = clock }

func (s *Store) evaluationTime(fallback time.Time) time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return fallback
}

func Open(path string, limits Limits) (*Store, error) {
	if limits.Channels < 1 || limits.Channels > 100000 || limits.History < 1 || limits.History > 1000000 || limits.Attention < 1 || limits.Attention > 4096 {
		return nil, errors.New("invalid perception storage limits")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	var memoryID string
	err = db.Update(func(tx *bolt.Tx) error {
		for _, name := range bucketNames {
			if _, err := tx.CreateBucketIfNotExists([]byte(name)); err != nil {
				return err
			}
		}
		meta := tx.Bucket([]byte("meta"))
		memoryID = string(meta.Get([]byte("memory_id")))
		if memoryID == "" {
			var nonce [16]byte
			if _, err := rand.Read(nonce[:]); err != nil {
				return err
			}
			memoryID = hex.EncodeToString(nonce[:])
			if err := meta.Put([]byte("memory_id"), []byte(memoryID)); err != nil {
				return err
			}
		}
		if decoded, err := hex.DecodeString(memoryID); err != nil || len(decoded) != 16 {
			return errors.New("invalid perception memory identity")
		}
		version := meta.Get([]byte("version"))
		if version != nil && string(version) != "1" {
			return errors.New("unsupported perception store version")
		}
		return meta.Put([]byte("version"), []byte("1"))
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db, limits: limits, memory: DefaultMemoryConfig(), appID: "dev.wendy.perception", memoryID: memoryID}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func get[T any](tx *bolt.Tx, bucket, key string) (out T, exists bool, err error) {
	b := tx.Bucket([]byte(bucket)).Get([]byte(key))
	if b == nil {
		return out, false, nil
	}
	err = json.Unmarshal(b, &out)
	return out, true, err
}

func put(tx *bolt.Tx, bucket, key string, value any) error {
	b, err := encode(value)
	if err != nil {
		return err
	}
	return tx.Bucket([]byte(bucket)).Put([]byte(key), b)
}

func sequenceKey(n uint64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, n)
	return b
}

type retainedObservation struct {
	LearningID  string      `json:"learning_id,omitempty"`
	Observation Observation `json:"observation"`
	ReceivedAt  time.Time   `json:"received_at"`
	IDKey       string      `json:"id_key"`
	Hash        string      `json:"hash"`
}

func observationIdentity(o Observation) string {
	b, _ := json.Marshal([]string{o.Channel.Key(), o.ID})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (s *Store) retain(tx *bolt.Tx, o Observation, now time.Time, hash string) error {
	b := tx.Bucket([]byte("observations"))
	n, err := b.NextSequence()
	if err != nil {
		return err
	}
	key := observationIdentity(o)
	row := retainedObservation{Observation: o, ReceivedAt: now, IDKey: key, Hash: hash}
	raw, err := encode(row)
	if err != nil {
		return err
	}
	if err := b.Put(sequenceKey(n), raw); err != nil {
		return err
	}
	if err := tx.Bucket([]byte("ids")).Put([]byte(key), []byte(hash)); err != nil {
		return err
	}
	for n > uint64(s.limits.History) {
		c := b.Cursor()
		k, v := c.First()
		if k == nil || binary.BigEndian.Uint64(k) > n-uint64(s.limits.History) {
			break
		}
		var old retainedObservation
		if err := json.Unmarshal(v, &old); err != nil {
			return err
		}
		if err := tx.Bucket([]byte("ids")).Delete([]byte(old.IDKey)); err != nil {
			return err
		}
		if err := b.Delete(k); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) event(tx *bolt.Tx, event Event) error {
	b := tx.Bucket([]byte("events"))
	n, err := b.NextSequence()
	if err != nil {
		return err
	}
	event.Sequence = n
	raw, err := encode(event)
	if err != nil {
		return err
	}
	if err := b.Put(sequenceKey(n), raw); err != nil {
		return err
	}
	for n > uint64(s.limits.History) {
		k, _ := b.Cursor().First()
		if k == nil || binary.BigEndian.Uint64(k) > n-uint64(s.limits.History) {
			break
		}
		if err := b.Delete(k); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) SetPolicy(p Policy) error {
	if err := p.Validate(); err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("policies"))
		if b.Get([]byte(p.Channel.Key())) == nil && b.Stats().KeyN >= s.limits.Channels {
			return ErrCapacity
		}
		return put(tx, "policies", p.Channel.Key(), p)
	})
}

type Query struct {
	Source   string
	Entity   string
	Property string
	Origin   string
	Limit    int
	After    string
}

func (q Query) matches(c Channel) bool {
	return (q.Source == "" || c.Source == q.Source) && (q.Entity == "" || c.Entity == q.Entity) && (q.Property == "" || c.Property == q.Property) && (q.Origin == "" || c.Origin == q.Origin || q.Origin == "physical" && timelineOriginMatches(q.Origin, c.Origin))
}

func (q Query) validate() error {
	if q.Limit < 1 || q.Limit > 1000 {
		return errors.New("query limit must be 1..1000")
	}
	if q.After != "" {
		if raw, err := hex.DecodeString(q.After); err != nil || len(raw) != 32 {
			return errors.New("invalid state cursor")
		}
	}
	return nil
}

// States evaluates freshness at query time, including immediately after restart.
// Historical values remain available but are explicitly stale or unavailable.
func (s *Store) States(q Query, now time.Time) ([]State, error) {
	if err := q.validate(); err != nil {
		return nil, err
	}
	rows := []State{}
	err := s.db.View(func(tx *bolt.Tx) error {
		now = s.evaluationTime(now)
		c := tx.Bucket([]byte("states")).Cursor()
		k, v := c.First()
		if q.After != "" {
			k, v = c.Seek([]byte(q.After))
			if k != nil && string(k) <= q.After {
				k, v = c.Next()
			}
		}
		for ; k != nil && len(rows) < q.Limit; k, v = c.Next() {
			var state State
			if err := json.Unmarshal(v, &state); err != nil {
				return err
			}
			if !q.matches(state.Observation.Channel) {
				continue
			}
			state.Status = stateStatus(state, now)
			rows = append(rows, state)
		}
		return nil
	})
	sort.Slice(rows, func(i, j int) bool { return rows[i].Observation.Channel.Key() < rows[j].Observation.Channel.Key() })
	return rows, err
}

func stateStatus(state State, now time.Time) string {
	if state.Observation.Quality == "unavailable" {
		return "unavailable"
	}
	if state.Observation.Quality != "good" {
		return "degraded"
	}
	if state.Observation.Uncertain {
		return "uncertain"
	}
	if state.Observation.ClockErrorMS == nil {
		return "unknown_time"
	}
	if !state.Fresh(now) {
		return "stale"
	}
	return "observed"
}

func (s *Store) Events(after uint64, limit int) ([]Event, error) {
	if limit < 1 || limit > 1000 {
		return nil, errors.New("event limit must be 1..1000")
	}
	rows := []Event{}
	err := s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket([]byte("events")).Cursor()
		for k, v := c.Seek(sequenceKey(after)); k != nil && len(rows) < limit; k, v = c.Next() {
			if binary.BigEndian.Uint64(k) <= after {
				continue
			}
			var event Event
			if err := json.Unmarshal(v, &event); err != nil {
				return err
			}
			rows = append(rows, event)
		}
		return nil
	})
	return rows, err
}

func policy(tx *bolt.Tx, channel Channel) (Policy, error) {
	p, ok, err := get[Policy](tx, "policies", channel.Key())
	if !ok {
		p = defaultPolicy(channel)
	}
	return p, err
}

func baselineKey(o Observation) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s", o.Channel.Key(), o.Unit, o.Context)))
	return hex.EncodeToString(h[:])
}
