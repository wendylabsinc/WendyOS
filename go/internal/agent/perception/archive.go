package perception

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

type ArchivedMedia struct {
	Kind       string    `json:"kind"`
	SHA256     string    `json:"sha256"`
	Bytes      int       `json:"bytes"`
	Pinned     bool      `json:"selected_for_timeline"`
	SavedAt    time.Time `json:"saved_at"`
	SelectedAt time.Time `json:"selected_at,omitempty"`
}

// mediaRow includes the eviction index key, which is not part of the read API.
type mediaRow struct {
	ArchivedMedia
	Sequence uint64 `json:"sequence"`
}

type EvidenceAvailability struct {
	Evidence
	Available bool       `json:"available"`
	Reason    string     `json:"reason,omitempty"`
	Kind      string     `json:"kind,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

func (s *Store) SetAppID(id string) error {
	if id == "" || len(id) > 128 || strings.TrimSpace(id) != id || strings.ContainsAny(id, "/\x00\r\n") {
		return errors.New("invalid perception application ID")
	}
	s.appID = id
	return nil
}

func mediaKey(kind, digest string) (string, error) {
	if kind != "frames" && kind != "audio" {
		return "", errors.New("media kind must be frames or audio")
	}
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != 32 || strings.ToLower(digest) != digest {
		return "", errors.New("media digest must be a lowercase SHA-256")
	}
	return kind + "/" + digest, nil
}

func mediaQueue(row mediaRow) string {
	if row.Pinned {
		return "media_pinned"
	}
	return "media_staging"
}
func mediaBytesCounter(row mediaRow) string { return mediaQueue(row) + "_bytes" }
func (s *Store) mediaExpires(row mediaRow) time.Time {
	if row.Pinned {
		return row.SelectedAt.Add(time.Duration(s.memory.RetentionDays) * 24 * time.Hour)
	}
	return row.SavedAt.Add(10 * time.Minute)
}

// CacheMedia is called only after Wendy Data acknowledges the original bytes.
// Recent inputs are staged briefly; selected timeline examples are promoted.
// Both queues have independent byte quotas and disclose eviction on reads.
func (s *Store) CacheMedia(kind string, payload []byte, now time.Time) error {
	if len(payload) == 0 || len(payload) > 160<<10 {
		return errors.New("media exceeds archive input limit")
	}
	digest := sha256.Sum256(payload)
	key, err := mediaKey(kind, hex.EncodeToString(digest[:]))
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		old, exists, err := get[mediaRow](tx, "media_index", key)
		if err != nil {
			return err
		}
		if exists && now.Before(s.mediaExpires(old)) {
			return nil
		}
		if exists {
			if err := s.deleteMedia(tx, key, old); err != nil {
				return err
			}
		}
		order, err := tx.Bucket([]byte("media_staging")).NextSequence()
		if err != nil {
			return err
		}
		row := mediaRow{ArchivedMedia: ArchivedMedia{Kind: kind, SHA256: hex.EncodeToString(digest[:]), Bytes: len(payload), SavedAt: now}, Sequence: order}
		if err := tx.Bucket([]byte("media_blobs")).Put([]byte(key), payload); err != nil {
			return err
		}
		if err := put(tx, "media_index", key, row); err != nil {
			return err
		}
		if err := tx.Bucket([]byte("media_staging")).Put(sequenceKey(order), []byte(key)); err != nil {
			return err
		}
		if err := putMemoryCounter(tx, "media_staging_bytes", memoryCounter(tx, "media_staging_bytes")+uint64(len(payload))); err != nil {
			return err
		}
		return s.pruneMedia(tx, now)
	})
}

func (s *Store) deleteMedia(tx *bolt.Tx, key string, row mediaRow) error {
	used := memoryCounter(tx, mediaBytesCounter(row))
	if row.Bytes < 0 || uint64(row.Bytes) > used {
		return errors.New("media accounting is inconsistent")
	}
	for _, bucket := range []string{"media_blobs", "media_index"} {
		if err := tx.Bucket([]byte(bucket)).Delete([]byte(key)); err != nil {
			return err
		}
	}
	if err := tx.Bucket([]byte(mediaQueue(row))).Delete(sequenceKey(row.Sequence)); err != nil {
		return err
	}
	return putMemoryCounter(tx, mediaBytesCounter(row), used-uint64(row.Bytes))
}

func (s *Store) pruneMedia(tx *bolt.Tx, now time.Time) error {
	for _, queue := range []string{"media_staging", "media_pinned"} {
		limit := s.memory.StagingMaxBytes
		if queue == "media_pinned" {
			limit = s.memory.MediaMaxBytes
		}
		for {
			_, key := tx.Bucket([]byte(queue)).Cursor().First()
			if key == nil {
				break
			}
			row, exists, err := get[mediaRow](tx, "media_index", string(key))
			if err != nil {
				return err
			}
			if !exists {
				return errors.New("missing media metadata")
			}
			if memoryCounter(tx, queue+"_bytes") <= uint64(limit) && now.Before(s.mediaExpires(row)) {
				break
			}
			if err := s.deleteMedia(tx, string(key), row); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) ownedMedia(ref Evidence) (string, string, bool) {
	for _, kind := range []string{"frames", "audio"} {
		if ref.SourceID == "app:"+s.appID+"/"+kind && ref.RecordID == ref.SHA256 {
			key, err := mediaKey(kind, ref.SHA256)
			return key, kind, err == nil
		}
	}
	return "", "", false
}

func (s *Store) pinEvidence(tx *bolt.Tx, refs []Evidence, now time.Time) error {
	for _, ref := range refs {
		key, _, ok := s.ownedMedia(ref)
		if !ok {
			continue
		}
		row, exists, err := get[mediaRow](tx, "media_index", key)
		if err != nil {
			return err
		}
		if !exists || !now.Before(s.mediaExpires(row)) {
			continue
		}
		oldQueue := mediaQueue(row)
		if err := tx.Bucket([]byte(oldQueue)).Delete(sequenceKey(row.Sequence)); err != nil {
			return err
		}
		if !row.Pinned {
			used := memoryCounter(tx, "media_staging_bytes")
			if row.Bytes < 0 || uint64(row.Bytes) > used {
				return errors.New("media accounting is inconsistent")
			}
			if err := putMemoryCounter(tx, "media_staging_bytes", used-uint64(row.Bytes)); err != nil {
				return err
			}
			if err := putMemoryCounter(tx, "media_pinned_bytes", memoryCounter(tx, "media_pinned_bytes")+uint64(row.Bytes)); err != nil {
				return err
			}
		}
		row.Pinned = true
		row.SelectedAt = now
		row.Sequence, err = tx.Bucket([]byte("media_pinned")).NextSequence()
		if err != nil {
			return err
		}
		if err := tx.Bucket([]byte("media_pinned")).Put(sequenceKey(row.Sequence), []byte(key)); err != nil {
			return err
		}
		if err := put(tx, "media_index", key, row); err != nil {
			return err
		}
	}
	return s.pruneMedia(tx, now)
}

func (s *Store) EvidenceStatus(ref Evidence, now time.Time) (EvidenceAvailability, error) {
	result := EvidenceAvailability{Evidence: ref, Reason: "media_not_in_local_archive"}
	key, kind, ok := s.ownedMedia(ref)
	if !ok {
		result.Reason = "external_or_native_sample_reference"
		return result, nil
	}
	result.Kind = kind
	err := s.db.View(func(tx *bolt.Tx) error {
		now = s.evaluationTime(now)
		row, exists, err := get[mediaRow](tx, "media_index", key)
		if err != nil {
			return err
		}
		if !exists {
			return nil
		}
		until := s.mediaExpires(row)
		result.ExpiresAt = &until
		if now.Before(until) && tx.Bucket([]byte("media_blobs")).Get([]byte(key)) != nil {
			result.Available = true
			result.Reason = ""
		} else {
			result.Reason = "media_expired"
		}
		return nil
	})
	return result, err
}

func (s *Store) ReadMedia(kind, digest string, now time.Time) (ArchivedMedia, []byte, error) {
	var result ArchivedMedia
	var payload []byte
	key, err := mediaKey(kind, digest)
	if err != nil {
		return result, nil, err
	}
	err = s.db.View(func(tx *bolt.Tx) error {
		now = s.evaluationTime(now)
		row, exists, err := get[mediaRow](tx, "media_index", key)
		if err != nil {
			return err
		}
		if !exists || !now.Before(s.mediaExpires(row)) {
			return errors.New("media expired, evicted or was never archived")
		}
		data := tx.Bucket([]byte("media_blobs")).Get([]byte(key))
		sum := sha256.Sum256(data)
		if len(data) != row.Bytes || hex.EncodeToString(sum[:]) != digest {
			return errors.New("archived media failed integrity validation")
		}
		result = row.ArchivedMedia
		payload = append([]byte(nil), data...)
		return nil
	})
	return result, payload, err
}

// Keep first/last inputs and a bounded sample of intermediate changes. A SHA
// reference remains in the timeline even when its separate media quota expires.
func selectedEvidence(entry TimelineEntry) []Evidence {
	var refs []Evidence
	seen := map[string]bool{}
	observations := []Observation{entry.First}
	observations = append(observations, entry.Examples...)
	if entry.Closed {
		observations = append(observations, entry.Last)
	}
	for _, o := range observations {
		for _, ref := range o.Evidence {
			key := ref.SourceID + "/" + ref.RecordID
			if ref.SHA256 != "" && !seen[key] && len(refs) < 8 {
				refs = append(refs, ref)
				seen[key] = true
			}
		}
	}
	return refs
}

func (s *Store) pinTimeline(tx *bolt.Tx, entry TimelineEntry, now time.Time) error {
	return s.pinEvidence(tx, selectedEvidence(entry), now)
}
