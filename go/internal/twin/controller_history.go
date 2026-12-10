// The live observer owns control. This database holds historical results only.
package twin

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/atomicfile"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	bolt "go.etcd.io/bbolt"
)

type savedCommand struct {
	Request robotCommandRequest     `json:"request"`
	Result  twinrobot.CommandResult `json:"result"`
}

func (s *Store) controllerHistory(write bool, fn func(*bolt.Tx) error) error {
	return s.database("controller-history.db", write, fn)
}

func (s *Store) database(name string, write bool, fn func(*bolt.Tx) error) error {
	path := filepath.Join(s.directory, name)
	// Short-lived transactions allow a replacement process to access the same
	// volume. Bolt serializes reservations even across overlapping processes.
	db, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: !write, Timeout: 2 * time.Second})
	if !write && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open %s: %w", name, err)
	}
	defer db.Close()
	if !write {
		return db.View(fn)
	}
	if err := db.Update(fn); err != nil {
		return err
	}
	return atomicfile.SyncDirectory(s.directory)
}

// A reservation is already a useful recovery record. Only the live session can
// answer "running". Losing it leaves an unknown outcome for the reserved ID.
func (s *Store) savedCommand(q robotCommandRequest, reserve bool) (*savedCommand, error) {
	if s == nil {
		return nil, nil
	}
	var existing *savedCommand
	err := s.controllerHistory(reserve, func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte("commands-v1"))
		key := []byte(q.Serial + "\x00" + q.RequestID)
		if bucket != nil {
			if raw := bucket.Get(key); raw != nil {
				var record savedCommand
				if err := json.Unmarshal(raw, &record); err != nil {
					return err
				}
				if record.Request.Serial != q.Serial || record.Request.RequestID != q.RequestID || record.Result.State == "" {
					return errors.New("invalid saved command receipt")
				}
				existing = &record
				return nil
			}
		}
		if !reserve {
			return nil
		}
		bucket, err := tx.CreateBucketIfNotExists([]byte("commands-v1"))
		if err != nil {
			return err
		}
		record := savedCommand{Request: q, Result: twinrobot.CommandResult{State: "unknown", Message: "The command was reserved but no final outcome was recorded."}}
		raw, err := json.Marshal(record)
		if err != nil {
			return err
		}
		return bucket.Put(key, raw)
	})
	return existing, err
}

func (s *Store) finishCommand(q robotCommandRequest, result twinrobot.CommandResult, diagnostics *localizationDiagnostics) error {
	if s == nil || result.State == "running" {
		return nil
	}
	return s.controllerHistory(true, func(tx *bolt.Tx) error {
		key := []byte(q.Serial + "\x00" + q.RequestID)
		bucket := tx.Bucket([]byte("commands-v1"))
		if bucket == nil || bucket.Get(key) == nil {
			return errors.New("missing command reservation")
		}
		raw, err := json.Marshal(savedCommand{Request: q, Result: result})
		if err != nil {
			return err
		}
		if err := bucket.Put(key, raw); err != nil {
			return err
		}
		if diagnostics != nil {
			return putLocalization(tx, q.Serial, diagnostics, false)
		}
		return nil
	})
}

func (s *Server) commandHistory(session *robotSession, q robotCommandRequest) (*savedCommand, error) {
	if session != nil {
		session.commandMu.Lock()
		defer session.commandMu.Unlock()
		if live, ok := session.commandReceipts[q.RequestID]; ok {
			return &savedCommand{Request: live.request, Result: live.result}, nil
		}
	}
	return s.Store.savedCommand(q, false)
}

func replyWithReceipt(w http.ResponseWriter, q robotCommandRequest, record *savedCommand) {
	if q.Action != "receipt" && !record.Request.sameCommand(q) {
		respond(w, nil, actionFailure("request_id_conflict", "request_id was already used for a different command"))
		return
	}
	respond(w, record.Result, nil)
}

func updateActiveReceipt(session *robotSession, q robotCommandRequest, result twinrobot.CommandResult) twinrobot.CommandResult {
	return session.recordCommandResult(q, result, nil)
}

func (session *robotSession) recordCommandResult(q robotCommandRequest, result twinrobot.CommandResult, diagnostics *localizationDiagnostics) twinrobot.CommandResult {
	session.commandMu.Lock()
	defer session.commandMu.Unlock()
	if old, ok := session.commandReceipts[q.RequestID]; ok && old.request == q {
		// Camera callbacks can arrive after the job that requested a view ends.
		if old.result.State != "running" {
			return old.result
		}
		if old.result.BlockedStep != "" {
			result.BlockedStep = old.result.BlockedStep
		}
		if result.BlockedStep != "" {
			// A successful search never completes the rejected keyboard step.
			result.LocalizationState = result.State
			if result.State == "completed" {
				result.State = "rejected"
			}
		}
		if err := old.store.finishCommand(q, result, diagnostics); err != nil {
			log.Printf("could not save controller outcome: %v", err)
			result = twinrobot.CommandResult{State: "unknown", Message: "The final command outcome could not be saved."}
		}
		old.result = result
		session.commandReceipts[q.RequestID] = old
	}
	return result
}

// The newest search for a robot owns its checkpoint. A finishing worker from
// an older observer cannot replace the newer search's diagnostics.
func (s *Store) checkpointLocalization(serial string, record *localizationDiagnostics, start bool) error {
	if s == nil {
		return nil
	}
	return s.controllerHistory(true, func(tx *bolt.Tx) error {
		return putLocalization(tx, serial, record, start)
	})
}

func putLocalization(tx *bolt.Tx, serial string, record *localizationDiagnostics, start bool) error {
	record.mu.Lock()
	data, err := json.Marshal(record)
	record.mu.Unlock()
	if err != nil {
		return err
	}
	bucket, err := tx.CreateBucketIfNotExists([]byte("localization-v1"))
	if err != nil {
		return err
	}
	key := []byte(serial)
	if !start {
		var owner struct{ RequestID string }
		previous := bucket.Get(key)
		if previous == nil {
			return nil
		}
		if err := json.Unmarshal(previous, &owner); err != nil {
			return err
		}
		if owner.RequestID != record.RequestID {
			return nil
		}
	}
	return bucket.Put(key, data)
}

func (s *Store) savedLocalization(serial string) (*localizationDiagnostics, error) {
	if s == nil {
		return nil, nil
	}
	var record *localizationDiagnostics
	err := s.controllerHistory(false, func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte("localization-v1"))
		if bucket == nil || bucket.Get([]byte(serial)) == nil {
			return nil
		}
		return json.Unmarshal(bucket.Get([]byte(serial)), &record)
	})
	if record != nil && record.State == "running" {
		record.State = "unknown"
		record.Message = "Last saved search checkpoint. The final outcome is unknown."
	}
	return record, err
}
