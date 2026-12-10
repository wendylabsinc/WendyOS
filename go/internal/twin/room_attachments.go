package twin

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	bolt "go.etcd.io/bbolt"
)

// RoomAttachment identifies content owned by a producer. The twin stores the
// reference without interpreting its type, fetching it or granting access to it.
type RoomAttachment struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Version    uint32 `json:"version"`
	Source     string `json:"source"`
	ContentRef string `json:"contentRef"`
	Frame      string `json:"frame,omitempty"`
	Units      string `json:"units,omitempty"`
}

type roomAttachmentPage struct {
	Items      []RoomAttachment `json:"items"`
	NextCursor string           `json:"nextCursor,omitempty"`
}

var (
	errAttachmentConflict = errors.New("attachment ID already identifies different content")
	errAttachmentFrame    = errors.New("unknown room frame for attachment")
)

func (a *RoomAttachment) validate(roomID, id string) error {
	if !validID(id) || !strings.EqualFold(id, a.ID) {
		return errors.New("attachment ID must match the UUID in the path")
	}
	a.ID = strings.ToLower(id)
	validText := func(s string, max int) bool {
		return strings.TrimSpace(s) != "" && len(s) <= max && !strings.ContainsFunc(s, unicode.IsControl)
	}
	if !validText(a.Type, 256) || a.Version == 0 || !validText(a.Source, 1024) {
		return errors.New("attachment requires a type, positive version and source")
	}
	ref, err := url.Parse(a.ContentRef)
	if err != nil || !ref.IsAbs() || !validText(a.ContentRef, 4096) || strings.ContainsFunc(a.ContentRef, unicode.IsSpace) {
		return errors.New("contentRef must be an absolute URI")
	}
	if a.Frame == "" && a.Units == "" {
		return nil
	}
	parent, revision, _ := strings.Cut(a.Frame, "/")
	if !strings.EqualFold(parent, roomID) || !validID(revision) || !validText(a.Units, 64) {
		return errors.New("spatial attachments require a frame in this room and units")
	}
	a.Frame = strings.ToLower(a.Frame)
	return nil
}

// Validate room membership under the same lock used by removal and rescan.
// Attachment writes have their own journal and never rewrite the room model.
func (s *Store) withAttachments(id string, write bool, fn func(Room, *bolt.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, err := s.roomSnapshot(id)
	if err != nil {
		return err
	}
	if entry.room.Removed {
		return fs.ErrNotExist
	}
	return s.database("room-attachments.db", write, func(tx *bolt.Tx) error { return fn(entry.room, tx) })
}

func (s *Store) putAttachment(id string, a RoomAttachment) error {
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return s.withAttachments(id, true, func(room Room, tx *bolt.Tx) error {
		if a.Frame != "" {
			_, revision, _ := strings.Cut(a.Frame, "/")
			if !s.hasRoomFrame(room, revision) {
				return errAttachmentFrame
			}
		}
		// Commit the UUID lookup and the ingestion-ordered record together.
		// An interrupted or repeated PUT cannot create a second page entry.
		index, err := tx.CreateBucketIfNotExists([]byte(id + "/ids"))
		if err != nil {
			return err
		}
		records, err := tx.CreateBucketIfNotExists([]byte(id + "/records"))
		if err != nil {
			return err
		}
		if key := index.Get([]byte(a.ID)); key != nil {
			if bytes.Equal(records.Get(key), raw) {
				return nil
			}
			return errAttachmentConflict
		}
		seq, err := records.NextSequence()
		if err != nil {
			return err
		}
		key := binary.BigEndian.AppendUint64(nil, seq)
		if err := records.Put(key, raw); err != nil {
			return err
		}
		return index.Put([]byte(a.ID), key)
	})
}

func (s *Store) getAttachment(id, attachmentID string) (RoomAttachment, error) {
	var a RoomAttachment
	err := s.withAttachments(id, false, func(_ Room, tx *bolt.Tx) error {
		index := tx.Bucket([]byte(id + "/ids"))
		if index == nil {
			return fs.ErrNotExist
		}
		key := index.Get([]byte(attachmentID))
		if key == nil {
			return fs.ErrNotExist
		}
		records := tx.Bucket([]byte(id + "/records"))
		if records == nil {
			return errors.New("missing attachment records")
		}
		return json.Unmarshal(records.Get(key), &a)
	})
	// A gateway that predates attachments may have no database yet.
	if err == nil && a.ID == "" {
		err = fs.ErrNotExist
	}
	return a, err
}

func (s *Store) listAttachments(id string, after uint64, limit int) (roomAttachmentPage, error) {
	page := roomAttachmentPage{Items: []RoomAttachment{}}
	err := s.withAttachments(id, false, func(_ Room, tx *bolt.Tx) error {
		records := tx.Bucket([]byte(id + "/records"))
		if records == nil {
			return nil
		}
		cursor := records.Cursor()
		start := binary.BigEndian.AppendUint64(nil, after)
		key, raw := cursor.Seek(start)
		if bytes.Equal(key, start) {
			key, raw = cursor.Next()
		}
		var last uint64
		for ; key != nil; key, raw = cursor.Next() {
			if len(page.Items) == limit {
				page.NextCursor = strconv.FormatUint(last, 10)
				break
			}
			var a RoomAttachment
			if err := json.Unmarshal(raw, &a); err != nil {
				return err
			}
			if len(key) != 8 {
				return errors.New("invalid attachment sequence")
			}
			page.Items = append(page.Items, a)
			last = binary.BigEndian.Uint64(key)
		}
		return nil
	})
	return page, err
}

func (s *Server) registerRoomAttachments(mux *http.ServeMux) {
	const collection = "/v1/rooms/{id}/attachments"
	mux.HandleFunc("GET "+collection, s.roomAttachments)
	mux.HandleFunc("GET "+collection+"/{attachment}", s.roomAttachments)
	mux.HandleFunc("PUT "+collection+"/{attachment}", s.roomAttachments)
}

func (s *Server) roomAttachments(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(r.PathValue("id"))
	attachmentID := strings.ToLower(r.PathValue("attachment"))
	if !validID(id) || (attachmentID != "" && !validID(attachmentID)) {
		http.Error(w, "invalid room or attachment UUID", http.StatusBadRequest)
		return
	}
	var value any
	var err error
	switch {
	case r.Method == http.MethodPut:
		var a RoomAttachment
		if !decode(w, r, &a, 16<<10) {
			return
		}
		if err := a.validate(id, attachmentID); err != nil {
			respond(w, nil, err)
			return
		}
		value, err = a, s.Store.putAttachment(id, a)
	case attachmentID != "":
		value, err = s.Store.getAttachment(id, attachmentID)
	default:
		var after uint64
		limit := 100
		if text := r.URL.Query().Get("after"); text != "" {
			after, err = strconv.ParseUint(text, 10, 64)
			if err != nil {
				http.Error(w, "invalid attachment cursor", http.StatusBadRequest)
				return
			}
		}
		if text := r.URL.Query().Get("limit"); text != "" {
			limit, err = strconv.Atoi(text)
			if err != nil || limit < 1 || limit > 256 {
				http.Error(w, "limit must be between 1 and 256", http.StatusBadRequest)
				return
			}
		}
		value, err = s.Store.listAttachments(id, after, limit)
	}
	switch {
	case err == nil:
		respond(w, value, nil)
	case errors.Is(err, fs.ErrNotExist):
		http.Error(w, "room or attachment not found", http.StatusNotFound)
	case errors.Is(err, errAttachmentConflict), errors.Is(err, errAttachmentFrame):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, "could not access room attachments", http.StatusInternalServerError)
	}
}
