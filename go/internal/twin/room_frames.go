package twin

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/atomicfile"
)

func (s *Server) registerRoomFrames(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/rooms/{id}/frames/{modelRevision}", func(w http.ResponseWriter, r *http.Request) {
		room, err := s.Store.ReadFrame(r.PathValue("id"), r.PathValue("modelRevision"))
		if errors.Is(err, fs.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		respondRoom(w, r, room, err)
	})
	mux.HandleFunc("PUT /v1/rooms/{id}/frames/{modelRevision}", func(w http.ResponseWriter, r *http.Request) {
		var input Room
		if !decode(w, r, &input, 190<<20) {
			return
		}
		if !strings.EqualFold(input.Site.ID, r.PathValue("id")) || !strings.EqualFold(input.Site.ModelRevision, r.PathValue("modelRevision")) {
			respond(w, nil, errors.New("room or frame ID mismatch"))
			return
		}
		room, err := s.Store.PutFrame(input)
		if errors.Is(err, fs.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		if err == nil && len(room.PreviousModelRevisions) > 0 {
			previous := room.PreviousModelRevisions
			s.retireFrame(room.Site.ID, previous[len(previous)-1])
		}
		respondRoom(w, r, room, err)
	})
}

// Original rooms keep their existing asset files. Each subsequent frame has
// immutable asset paths so even a concurrent Get can finish reading its frame.
func (s *Store) roomAssetPath(r Room, suffix string) (string, error) {
	if len(r.PreviousModelRevisions) == 0 {
		return s.path(r.Site.ID, suffix)
	}
	base, err := s.frameBase(r.Site.ID, r.Site.ModelRevision)
	if err != nil {
		return "", err
	}
	if suffix != ".usdz" && suffix != ".visual-map" {
		return "", errors.New("invalid room asset")
	}
	return base + suffix, nil
}

func (s *Store) frameBase(id, revision string) (string, error) {
	if !validID(id) || !validID(revision) {
		return "", errors.New("invalid room or frame ID")
	}
	return filepath.Join(s.directory, strings.ToLower(id)+"."+strings.ToLower(revision)), nil
}

func validateRoomAssets(r Room) error {
	if len(r.Model) > 128<<20 || (len(r.Model) > 0 && !bytes.HasPrefix(r.Model, []byte("PK\x03\x04"))) {
		return errors.New("invalid model")
	}
	if len(r.VisualMap) > 64<<20 || (len(r.VisualMap) > 0 && !json.Valid(r.VisualMap)) {
		return errors.New("invalid visual map")
	}
	return nil
}

func previousFrameIndex(r Room, revision string) int {
	return slices.IndexFunc(r.PreviousModelRevisions, func(saved string) bool { return strings.EqualFold(saved, revision) })
}

func (s *Store) hasRoomFrame(r Room, revision string) bool {
	return strings.EqualFold(r.Site.ModelRevision, revision) || previousFrameIndex(r, revision) >= 0
}

// A power cut can leave staged meshes too large to abandon on a gateway.
// The marker identifies at most one unfinished capture per room. Recover its
// space before staging another one, without touching any published frame.
func (s *Store) stageFrame(current Room, revision string) (string, error) {
	marker := filepath.Join(s.directory, strings.ToLower(current.Site.ID)+".pending-frame")
	pending, err := os.ReadFile(marker)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err == nil && !s.hasRoomFrame(current, string(pending)) {
		base, err := s.frameBase(current.Site.ID, string(pending))
		if err != nil {
			return "", err
		}
		for _, suffix := range []string{".usdz", ".visual-map", ".request"} {
			if err := os.Remove(base + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return "", err
			}
		}
	}
	return marker, atomicfile.Write(marker, []byte(revision), 0600)
}

// ReadFrame includes retired geometry for replay. Robot orders use Frame,
// which accepts only the current, active revision.
func (s *Store) ReadFrame(id, revision string) (Room, error) {
	base, err := s.frameBase(id, revision)
	if err != nil {
		return Room{}, err
	}
	s.mu.Lock()
	current, err := s.read(id)
	s.mu.Unlock()
	if err != nil {
		return Room{}, err
	}
	frame := current
	if !strings.EqualFold(current.Site.ModelRevision, revision) {
		index := previousFrameIndex(current, revision)
		if index < 0 {
			return Room{}, fs.ErrNotExist
		}
		data, err := os.ReadFile(base + ".frame")
		if err != nil {
			return Room{}, err
		}
		frame = Room{}
		if err := json.Unmarshal(data, &frame); err != nil {
			return Room{}, err
		}
		if !strings.EqualFold(frame.Site.ID, id) || !strings.EqualFold(frame.Site.ModelRevision, revision) {
			return Room{}, errors.New("saved frame identity mismatch")
		}
		frame.PreviousModelRevisions = current.PreviousModelRevisions[:index]
	}
	frame.FloorTiles = FloorTiles(frame.Points)
	return s.assets(frame)
}

// PutFrame stages a new capture and freezes the previous frame before the
// atomic room metadata write publishes both. Only the committed room head
// grants visibility to a frame. A stale writer cannot reactivate an archive.
func (s *Store) PutFrame(input Room) (Room, error) {
	if err := validateSite(input.Site); err != nil {
		return Room{}, err
	}
	if err := validateRoomAssets(input); err != nil {
		return Room{}, err
	}
	if len(input.VisualMap) > 0 && len(input.Model) == 0 {
		return Room{}, errors.New("a visual map requires a model")
	}
	if input.Removed {
		return Room{}, errors.New("cannot remove a room by replacing its frame")
	}
	base, err := s.frameBase(input.Site.ID, input.Site.ModelRevision)
	if err != nil {
		return Room{}, err
	}
	request, err := json.Marshal(struct {
		Site     Site
		Revision uint64
	}{input.Site, input.Revision})
	if err != nil {
		return Room{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old, err := s.read(input.Site.ID)
	if err != nil {
		return Room{}, err
	}
	if old.Removed {
		return Room{}, ErrConflict
	}
	if strings.EqualFold(old.Site.ModelRevision, input.Site.ModelRevision) {
		if len(old.PreviousModelRevisions) == 0 {
			return Room{}, ErrConflict
		}
		saved, err := os.ReadFile(base + ".request")
		if err != nil {
			return Room{}, err
		}
		if !sameJSONAsset(saved, request) {
			return Room{}, ErrConflict
		}
		current, err := s.assets(old)
		if err != nil {
			return Room{}, err
		}
		if !bytes.Equal(current.Model, input.Model) || !sameJSONAsset(current.VisualMap, input.VisualMap) {
			return Room{}, ErrConflict
		}
		current.FloorTiles = FloorTiles(current.Points)
		return current, nil
	}
	if input.Revision < old.siteEditRevision || input.Revision > old.Revision || previousFrameIndex(old, input.Site.ModelRevision) >= 0 {
		return Room{}, ErrConflict
	}

	next := Room{
		Site: input.Site, Revision: old.Revision + 1, siteEditRevision: old.Revision + 1,
		Model: input.Model, VisualMap: input.VisualMap,
		HasModel: len(input.Model) > 0, HasVisualMap: len(input.VisualMap) > 0,
		PreviousModelRevisions: append(slices.Clone(old.PreviousModelRevisions), old.Site.ModelRevision),
	}
	oldBase, err := s.frameBase(old.Site.ID, old.Site.ModelRevision)
	if err != nil {
		return Room{}, err
	}
	// The current head owns the ordered history, including each archive's prefix.
	archived := old
	archived.PreviousModelRevisions = nil
	archive, err := json.Marshal(archived)
	if err != nil {
		return Room{}, err
	}
	if err := atomicfile.Write(oldBase+".frame", archive, 0600); err != nil {
		return Room{}, err
	}
	marker, err := s.stageFrame(old, next.Site.ModelRevision)
	if err != nil {
		return Room{}, err
	}
	var staged []string
	defer func() {
		for _, path := range staged {
			_ = os.Remove(path)
		}
	}()
	if next.HasModel {
		if err := atomicfile.Write(base+".usdz", next.Model, 0600); err != nil {
			return Room{}, err
		}
		staged = append(staged, base+".usdz")
	}
	if next.HasVisualMap {
		if err := atomicfile.Write(base+".visual-map", next.VisualMap, 0600); err != nil {
			return Room{}, err
		}
		staged = append(staged, base+".visual-map")
	}
	if err := atomicfile.Write(base+".request", request, 0600); err != nil {
		return Room{}, err
	}
	staged = append(staged, base+".request")
	if err := s.write(next); err != nil {
		// Directory sync can fail after the head rename. Keep assets when the
		// new head is visible or the outcome cannot be read back.
		head, readErr := s.roomSnapshot(next.Site.ID)
		if readErr != nil || strings.EqualFold(head.room.Site.ModelRevision, next.Site.ModelRevision) {
			staged = nil
		}
		return Room{}, err
	}
	staged = nil
	// A marker surviving this cleanup refers to a committed frame.
	_ = os.Remove(marker)
	return next, nil
}
