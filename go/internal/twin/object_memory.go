package twin

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/atomicfile"
	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
)

// A visual-only sighting belongs to the observing camera. It has no room
// coordinates and cannot be used by the navigation controller.
func (s *Store) visualSightings(serial string) (string, map[string]time.Time, error) {
	path := filepath.Join(s.directory, fmt.Sprintf("go2-%x.sightings", sha256.Sum256([]byte(serial))))
	data, err := os.ReadFile(path)
	sightings := map[string]time.Time{}
	if errors.Is(err, os.ErrNotExist) {
		return path, sightings, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &sightings)
	}
	if err == nil && sightings == nil {
		err = errors.New("invalid Go2 sightings")
	}
	return path, sightings, err
}

func (s *Store) saveVisualSighting(serial, name string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, sightings, err := s.visualSightings(serial)
	if err != nil {
		return err
	}
	if !at.After(sightings[name]) {
		return nil
	}
	sightings[name] = at.UTC()
	if len(sightings) > 64 {
		oldest := name
		for key, stamp := range sightings {
			if stamp.Before(sightings[oldest]) || stamp.Equal(sightings[oldest]) && key < oldest {
				oldest = key
			}
		}
		delete(sightings, oldest)
	}
	data, err := json.Marshal(sightings)
	if err != nil {
		return err
	}
	return atomicfile.Write(path, data, 0600)
}

func (s *Server) rememberVisualSighting(serial, query string, at time.Time) {
	name := normalizeObject(query, 160)
	if s.Store == nil || !unitree.ValidSerial(serial) || name == "" || at.IsZero() {
		return
	}
	if err := s.Store.saveVisualSighting(serial, name, at); err != nil {
		log.Printf("find %q: camera sighting not saved: %v", name, err)
	}
}

type mappedSighting struct {
	Room   string    `json:"room"`
	Frame  string    `json:"frame"`
	SeenAt time.Time `json:"seen_at"`
	X      float64   `json:"x"`
	Z      float64   `json:"z"`
}

type recalledObject struct {
	Query         string          `json:"query"`
	RoomFilter    string          `json:"room_filter,omitempty"`
	CameraSeen    *time.Time      `json:"camera_seen,omitempty"`
	Mapped        *mappedSighting `json:"mapped,omitempty"`
	Description   string          `json:"description,omitempty"`
	Choices       []string        `json:"choices,omitempty"`
	MatchingRooms int             `json:"matching_rooms"`
}

func (s *Store) recallObject(serial, query, roomName string) (recalledObject, error) {
	result := recalledObject{Query: query, RoomFilter: roomName}
	rooms, err := s.List()
	if err != nil {
		return result, err
	}
	name := normalizeObject(query, 160)
	var visual map[string]time.Time
	if roomName == "" {
		s.mu.Lock()
		_, visual, err = s.visualSightings(serial)
		s.mu.Unlock()
		if err != nil {
			return result, err
		}
	}
	// A shorter description can refer to several different recorded labels.
	// Never merge two candidates on the strength of a shared word.
	candidates := map[string]bool{}
	collect := func(label string) {
		if strings.Contains(" "+label+" ", " "+name+" ") {
			candidates[label] = true
		}
	}
	for label := range visual {
		collect(label)
	}
	rooms = slices.DeleteFunc(rooms, func(r Room) bool { return r.Removed || roomName != "" && !strings.EqualFold(roomName, r.Site.Name) })
	for _, r := range rooms {
		for label := range r.Objects {
			collect(label)
		}
	}
	if len(candidates) == 0 {
		return result, nil
	}
	if len(candidates) > 1 && !candidates[name] {
		for label := range candidates {
			result.Choices = append(result.Choices, label)
		}
		slices.Sort(result.Choices)
		result.Choices = result.Choices[:min(len(result.Choices), 8)]
		return result, nil
	}
	if !candidates[name] {
		for label := range candidates {
			name = label
		}
	}
	result.Description = name
	if at, ok := visual[name]; ok {
		result.CameraSeen = &at
	}
	for _, room := range rooms {
		point, ok := room.Objects[name]
		if !ok || point.SeenUnix <= 0 {
			continue
		}
		result.MatchingRooms++
		at := time.Unix(point.SeenUnix, int64(point.SeenNanos)).UTC()
		if result.Mapped == nil || at.After(result.Mapped.SeenAt) {
			result.Mapped = &mappedSighting{Room: room.Site.Name, Frame: room.Site.ID + "/" + room.Site.ModelRevision, SeenAt: at, X: point.X, Z: point.Z}
		}
	}
	return result, nil
}
