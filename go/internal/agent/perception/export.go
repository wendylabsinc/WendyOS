package perception

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	bolt "go.etcd.io/bbolt"
)

type TimelineRecorder interface {
	RecordTimeline(context.Context, TimelineEntry) (RecordingReceipt, error)
}

func (r WendyRecorder) RecordTimeline(ctx context.Context, entry TimelineEntry) (RecordingReceipt, error) {
	payload, err := encode(entry)
	if err != nil {
		return RecordingReceipt{}, err
	}
	return r.commit(ctx, &pb.Record{Id: fmt.Sprintf("%s-r%d", entry.ID, entry.Revision), Payload: payload})
}

type exportMark struct {
	Revision uint64    `json:"revision"`
	At       time.Time `json:"at"`
}
type ExportStatus struct {
	Acknowledged      uint64    `json:"acknowledged_snapshots"`
	Failures          uint64    `json:"failed_attempts"`
	EvictedUnexported uint64    `json:"evicted_unexported_entries"`
	LastAcknowledged  time.Time `json:"last_acknowledged,omitempty"`
	PendingID         string    `json:"pending_id,omitempty"`
	LastError         string    `json:"last_error,omitempty"`
}

// One immutable pending snapshot survives ambiguous acknowledgements and
// process restarts. Scan position rotates across entries so a noisy channel
// cannot starve quiet ones. Unsent revisions coalesce; raw readings have their
// own journal. Export never holds a database transaction during socket I/O.
func (s *Store) prepareExport(now time.Time) (*TimelineEntry, error) {
	var pending *TimelineEntry
	err := s.db.Update(func(tx *bolt.Tx) error {
		entry, exists, err := get[TimelineEntry](tx, "meta", "export_pending")
		if err != nil {
			return err
		}
		if exists {
			pending = &entry
			return nil
		}
		meta := tx.Bucket([]byte("meta"))
		after := meta.Get([]byte("export_scan_after"))
		cursor := tx.Bucket([]byte("timeline")).Cursor()
		key, raw := cursor.First()
		if after != nil {
			key, raw = cursor.Seek(after)
			if key != nil && string(key) <= string(after) {
				key, raw = cursor.Next()
			}
		}
		if key == nil {
			return meta.Delete([]byte("export_scan_after"))
		}
		for scanned := 0; key != nil && scanned < 256; scanned++ {
			var entry TimelineEntry
			if err := json.Unmarshal(raw, &entry); err != nil {
				return err
			}
			if err := meta.Put([]byte("export_scan_after"), key); err != nil {
				return err
			}
			mark, _, err := get[exportMark](tx, "timeline_exports", string(key))
			if err != nil {
				return err
			}
			if mark.Revision < entry.Revision && (entry.Closed || mark.At.IsZero() || now.Sub(mark.At) >= time.Minute) {
				if err := put(tx, "meta", "export_pending", entry); err != nil {
					return err
				}
				pending = &entry
				return nil
			}
			key, raw = cursor.Next()
		}
		return nil
	})
	return pending, err
}

func (s *Store) ExportTimeline(ctx context.Context, recorder TimelineRecorder, now time.Time) (bool, error) {
	pending, err := s.prepareExport(now)
	if err != nil || pending == nil {
		return false, err
	}
	receipt, sendErr := recorder.RecordTimeline(ctx, *pending)
	if sendErr == nil && (receipt.RecordID != fmt.Sprintf("%s-r%d", pending.ID, pending.Revision) || (receipt.State != "COMMITTED" && receipt.State != "DUPLICATE")) {
		sendErr = fmt.Errorf("invalid timeline recording acknowledgement")
	}
	err = s.db.Update(func(tx *bolt.Tx) error {
		state, _, err := get[ExportStatus](tx, "meta", "export_status")
		if err != nil {
			return err
		}
		if sendErr != nil {
			state.Failures++
			state.PendingID = pending.ID
			state.LastError = "Wendy Data timeline acknowledgement unavailable"
			return put(tx, "meta", "export_status", state)
		}
		key, _ := timelineKey(pending.ID)
		if tx.Bucket([]byte("timeline")).Get(key) != nil {
			if err := put(tx, "timeline_exports", string(key), exportMark{Revision: pending.Revision, At: now}); err != nil {
				return err
			}
		}
		if err := tx.Bucket([]byte("meta")).Delete([]byte("export_pending")); err != nil {
			return err
		}
		state.Acknowledged++
		state.LastAcknowledged = now
		state.LastError = ""
		state.PendingID = ""
		return put(tx, "meta", "export_status", state)
	})
	if err != nil {
		return false, err
	}
	return sendErr == nil, sendErr
}

func (s *Store) ExportStatus() (ExportStatus, error) {
	var state ExportStatus
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		state, _, err = get[ExportStatus](tx, "meta", "export_status")
		state.EvictedUnexported = memoryCounter(tx, "timeline_unexported_evicted")
		return err
	})
	return state, err
}
