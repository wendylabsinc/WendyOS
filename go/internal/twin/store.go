// Package twin owns the persisted, shared room state on Linux.
package twin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/chairsurvey"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

type Point struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	Z float64 `json:"z"`
}
type Site struct {
	Version            int               `json:"version"`
	ID                 string            `json:"id"`
	Name               string            `json:"name"`
	ModelRevision      string            `json:"modelRevision"`
	MetresPerModelUnit float64           `json:"metresPerModelUnit"`
	Cameras            []json.RawMessage `json:"cameras"`
	CaptureLocation    *json.RawMessage  `json:"captureLocation,omitempty"`
}
type Room struct {
	siteEditRevision uint64
	// Committed frames in chronological order, excluding the current frame.
	PreviousModelRevisions  []string                  `json:"previousModelRevisions,omitempty"`
	HasLocalizationGeometry bool                      `json:"hasLocalizationGeometry"`
	LocalizationGeometry    *RoomLocalizationGeometry `json:"localizationGeometry,omitempty"`

	HasModel     bool                         `json:"hasModel"`
	HasVisualMap bool                         `json:"hasVisualMap"`
	FloorTiles   []Point                      `json:"floorTiles,omitempty"`
	References   map[string][]sitenav.Surface `json:"references,omitempty"`
	Site         Site                         `json:"site"`
	Revision     uint64                       `json:"revision"`
	Model        []byte                       `json:"model,omitempty"`
	VisualMap    json.RawMessage              `json:"visualMap,omitempty"`
	Points       []Point                      `json:"points,omitempty"`
	PointLayers  map[string][]Point           `json:"pointLayers,omitempty"`
	LegacyPoints []Point                      `json:"legacyPoints,omitempty"`
	Removed      bool                         `json:"removed"`
	Sources      map[string]uint64            `json:"sources,omitempty"`
	// Where a robot last saw a named object. A hint for the next search, never
	// proof that the object is still there.
	Objects map[string]RoomObject `json:"objects,omitempty"`
	// Latest completed chair survey per query in this room revision.
	Surveys map[string]chairsurvey.Result `json:"surveys,omitempty"`
	// Operator-named destinations are separate from transient object sightings.
	Waypoints map[string]RoomObject `json:"waypoints,omitempty"`
	// Each recognized place is anchored to a localized camera viewpoint.
	RecognizedPlaces map[string][]RoomObject `json:"recognizedPlaces,omitempty"`
}

// siteEditRevision is local concurrency metadata. A scan can span many automatic
// mapping revisions, while a rename, camera edit or removal invalidates that scan.
type storedRoom struct {
	Room
	SiteEditRevision uint64 `json:"siteEditRevision"`
}
type RoomObject struct {
	X         float64 `json:"x"`
	Z         float64 `json:"z"`
	SeenUnix  int64   `json:"seenUnix"`
	SeenNanos int     `json:"seenNanos,omitempty"`
}

func (a RoomObject) olderThan(b RoomObject) bool {
	return a.SeenUnix < b.SeenUnix || (a.SeenUnix == b.SeenUnix && a.SeenNanos < b.SeenNanos)
}

// SaveObject records a sighting. It keeps at most 64 objects, dropping the oldest.
func (s *Store) SaveObject(frame, name string, object RoomObject) error {
	return s.withRoomFrame(frame, func(entry *cachedRoom) error {
		if previous, ok := entry.room.Objects[name]; ok && !previous.olderThan(object) {
			return nil
		}
		r := cloneRoom(entry.room)
		if r.Objects == nil {
			r.Objects = map[string]RoomObject{}
		}
		r.Objects[name] = object
		for len(r.Objects) > 64 {
			oldest := name
			for key, v := range r.Objects {
				if v.olderThan(r.Objects[oldest]) {
					oldest = key
				}
			}
			delete(r.Objects, oldest)
		}
		r.Revision++
		return s.write(r)
	})
}

type Store struct {
	mu        sync.Mutex
	directory string
	rooms     map[string]*cachedRoom
	roomBytes int64
	roomTick  uint64
}

func NewStore(directory string) (*Store, error) {
	if err := os.MkdirAll(directory, 0700); err != nil {
		return nil, err
	}
	return &Store{directory: directory}, nil
}
func validID(id string) bool { _, e := uuid.Parse(id); return e == nil && len(id) == 36 }

// Validate the complete filename before joining it to the trusted data directory.
var roomFilename = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.(json|usdz|visual-map)$`)

func (s *Store) path(id, suffix string) (string, error) {
	if !validID(id) {
		return "", errors.New("invalid room ID")
	}
	name := strings.ToLower(id) + suffix
	if !roomFilename.MatchString(name) {
		return "", errors.New("invalid room filename")
	}
	return filepath.Join(s.directory, name), nil
}
func (s *Store) read(id string) (Room, error) {
	entry, err := s.roomSnapshot(id)
	if err != nil {
		return Room{}, err
	}
	return cloneRoom(entry.room), nil
}
func (s *Store) State(id string) (Room, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, err := s.roomSnapshot(id)
	if err != nil {
		return Room{}, err
	}
	floor := s.roomFloor(id, entry)
	room := cloneRoom(entry.room)
	room.FloorTiles = append([]Point{}, floor...)
	return room, nil
}
func (s *Store) assets(r Room) (Room, error) {
	if !validID(r.Site.ID) {
		return r, errors.New("invalid room ID")
	}
	var e error
	if r.HasModel {
		path, err := s.roomAssetPath(r, ".usdz")
		if err != nil {
			return r, err
		}
		r.Model, e = os.ReadFile(path)
		if e != nil {
			return r, e
		}
	}
	if r.HasVisualMap {
		path, err := s.roomAssetPath(r, ".visual-map")
		if err != nil {
			return r, err
		}
		r.VisualMap, e = os.ReadFile(path)
		if e != nil {
			return r, e
		}
	}
	return r, nil
}
func (s *Store) Get(id string) (Room, error) {
	r, e := s.State(id)
	if e != nil {
		return r, e
	}
	return s.assets(r)
}
func (s *Store) writeAsset(id, suffix string, data []byte) error {
	path, e := s.path(id, suffix)
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(s.directory, ".asset-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(data); e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e != nil {
		return e
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func (s *Store) List() ([]Room, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := []Room{}
	entries, e := os.ReadDir(s.directory)
	if e != nil {
		return nil, e
	}
	for _, entry := range entries {
		name := entry.Name()
		if filepath.Ext(name) != ".json" {
			continue
		}
		id := name[:len(name)-5]
		if !validID(id) {
			continue
		}
		entry, e := s.roomSnapshot(id)
		if e != nil {
			return nil, e
		}
		result = append(result, roomListItem(entry.room))
	}
	return result, nil
}

var ErrConflict = errors.New("room changed; refresh before editing")

func (s *Store) write(r Room) error {
	path, e := s.path(r.Site.ID, ".json")
	if e != nil {
		return e
	}
	r.FloorTiles = nil
	r.Model = nil
	r.VisualMap = nil
	siteEditRevision := r.siteEditRevision
	if siteEditRevision == 0 {
		siteEditRevision = r.Revision
	}
	b, e := json.Marshal(storedRoom{Room: r, SiteEditRevision: siteEditRevision})
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(s.directory, ".room-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(b); e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e != nil {
		return e
	}
	if closeErr != nil {
		return closeErr
	}
	if e = os.Rename(f.Name(), path); e != nil {
		return e
	}
	s.forgetRoom(r.Site.ID)
	d, e := os.Open(s.directory)
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}
func (s *Store) Put(r Room) (Room, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := validateSite(r.Site); e != nil {
		return r, e
	}
	if err := validateRoomAssets(r); err != nil {
		return r, err
	}
	old, e := s.read(r.Site.ID)
	if e != nil && !os.IsNotExist(e) {
		return r, e
	}
	if e == nil && old.Revision != r.Revision || os.IsNotExist(e) && r.Revision != 0 {
		return r, ErrConflict
	}
	// Clients cannot rewrite robot observations, sequence guards, or geometry frames.
	if e == nil {
		if !strings.EqualFold(old.Site.ModelRevision, r.Site.ModelRevision) {
			return r, errors.New("use the room's frames endpoint for a different coordinate frame")
		}
		// Older clients omit the original scan's GPS and compass on room edits.
		if r.Site.CaptureLocation == nil {
			r.Site.CaptureLocation = old.Site.CaptureLocation
		}
		old, e = s.assets(old)
		if e != nil {
			return r, e
		}
		if r.Model == nil {
			r.Model = old.Model
		}
		if r.VisualMap == nil {
			r.VisualMap = old.VisualMap
		}
		if !bytes.Equal(r.Model, old.Model) || !sameJSONAsset(r.VisualMap, old.VisualMap) || r.Site.MetresPerModelUnit != old.Site.MetresPerModelUnit {
			return r, errors.New("room geometry and scale are immutable within a frame. Contribute registered observations or create a new frame")
		}
		r.PreviousModelRevisions = old.PreviousModelRevisions
		r.LocalizationGeometry = old.LocalizationGeometry
		r.HasLocalizationGeometry = old.HasLocalizationGeometry
		r.VisualMap = old.VisualMap
		r.HasModel = old.HasModel
		r.HasVisualMap = old.HasVisualMap
		r.References = old.References
		r.Objects = old.Objects
		r.Surveys = old.Surveys
		r.Waypoints = old.Waypoints
		r.RecognizedPlaces = old.RecognizedPlaces
		r.Points = old.Points
		r.PointLayers = old.PointLayers
		r.LegacyPoints = old.LegacyPoints
		r.Sources = old.Sources
	} else {
		r.PreviousModelRevisions = nil
		r.LocalizationGeometry = nil
		r.HasLocalizationGeometry = false
		r.HasModel = len(r.Model) > 0
		r.HasVisualMap = len(r.VisualMap) > 0
		if r.HasModel {
			if e = s.writeAsset(r.Site.ID, ".usdz", r.Model); e != nil {
				return r, e
			}
		}
		if r.HasVisualMap {
			if !r.HasModel {
				return r, errors.New("invalid visual map")
			}
			if e = s.writeAsset(r.Site.ID, ".visual-map", r.VisualMap); e != nil {
				return r, e
			}
		}
		r.Points = nil
		r.PointLayers = nil
		r.LegacyPoints = nil
		r.References = nil
		r.Objects = nil
		r.Surveys = nil
		r.Waypoints = nil
		r.RecognizedPlaces = nil
		r.Sources = nil
	}
	r.Revision++
	r.siteEditRevision = r.Revision
	r.FloorTiles = FloorTiles(r.Points)
	return r, s.write(r)
}

type Contribution struct {
	Replace       bool      `json:"-"` // internal accumulated-map update, never client intent
	Transform     []float64 `json:"transform,omitempty"`
	Source        string    `json:"source"`
	Sequence      uint64    `json:"sequence"`
	ModelRevision string    `json:"modelRevision"`
	// Points are Y-up metres; Transform optionally registers the scan to the room.
	Points []Point `json:"points"`
}

func (s *Store) Contribute(id string, c Contribution) error {
	return s.contribute(id, c, nil)
}

func (s *Store) contribute(id string, c Contribution, updateLayer func([]Point) []Point) error {
	if len(c.Transform) != 0 && len(c.Transform) != 4 {
		return errors.New("invalid scan registration")
	}
	for _, v := range c.Transform {
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > 10000 {
			return errors.New("invalid scan registration")
		}
	}
	if len(c.Transform) == 4 {
		t := c.Transform
		cs, sn := math.Cos(t[3]), math.Sin(t[3])
		for i, p := range c.Points {
			c.Points[i] = Point{cs*p.X + sn*p.Z + t[0], p.Y + t[1], -sn*p.X + cs*p.Z + t[2]}
		}
	}
	if err := validateScanPoints(c); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, e := s.read(id)
	if e != nil {
		return e
	}
	if r.Removed || !strings.EqualFold(r.Site.ModelRevision, c.ModelRevision) {
		return errors.New("room frame mismatch")
	}
	if r.Sources == nil {
		r.Sources = map[string]uint64{}
	}
	if c.Sequence <= r.Sources[c.Source] {
		return ErrConflict
	}
	if len(r.Sources) >= 256 && r.Sources[c.Source] == 0 {
		return errors.New("too many contributors")
	}
	r.initializePointLayers()
	points := c.Points
	if !c.Replace {
		layer := r.PointLayers[c.Source]
		if updateLayer != nil {
			layer = updateLayer(layer)
		}
		points = append(layer, points...)
	}
	r.PointLayers[c.Source] = voxelPoints(points)
	count := len(r.LegacyPoints)
	for _, layer := range r.PointLayers {
		count += len(layer)
	}
	if count > 400000 {
		return fmt.Errorf("room exceeds 400000 source voxels")
	}
	r.rebuildPoints()
	if len(r.Points) > 200000 {
		return fmt.Errorf("room exceeds 200000 voxels")
	}
	r.Sources[c.Source] = c.Sequence
	r.Revision++
	return s.write(r)
}

// Legacy mixed-source clouds have no point ownership. Preserve those rather
// than guessing which observations may be removed. Sole-source rooms migrate
// exactly, allowing their next accumulated scan to replace old drift trails.
func (r *Room) initializePointLayers() {
	if r.PointLayers != nil {
		return
	}
	r.PointLayers = map[string][]Point{}
	if len(r.Sources) == 1 {
		for source := range r.Sources {
			r.PointLayers[source] = r.Points
		}
	} else {
		r.LegacyPoints = r.Points
	}
}

func voxelKey(p Point) [3]int {
	return [3]int{int(math.Floor(p.X * 10)), int(math.Floor(p.Y * 10)), int(math.Floor(p.Z * 10))}
}

func voxelPoints(points []Point) []Point {
	voxels := map[[3]int]Point{}
	for _, p := range points {
		voxels[voxelKey(p)] = p
	}
	out := make([]Point, 0, len(voxels))
	for _, p := range voxels {
		out = append(out, p)
	}
	return out
}

func (r *Room) rebuildPoints() {
	points := append([]Point(nil), r.LegacyPoints...)
	for _, layer := range r.PointLayers {
		points = append(points, layer...)
	}
	r.Points = voxelPoints(points)
	r.FloorTiles = FloorTiles(r.Points)
}

var errRoomFrameChanged = errors.New("room frame changed")

func (s *Store) Frame(frame string) (Room, error) {
	parts := strings.Split(frame, "/")
	if len(parts) != 2 {
		return Room{}, errors.New("invalid room frame")
	}
	s.mu.Lock()
	r, e := s.read(parts[0])
	s.mu.Unlock()
	if e != nil {
		return r, e
	}
	if r.Removed || !strings.EqualFold(r.Site.ModelRevision, parts[1]) {
		return r, errRoomFrameChanged
	}
	return r, nil
}

// Confirmed references are room state, shared between operators and persisted.
func (s *Store) SaveReferences(frame, serial string, points []sitenav.Surface) error {
	parts := strings.Split(frame, "/")
	if len(parts) != 2 {
		return errors.New("invalid room frame")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.read(parts[0])
	if err != nil {
		return err
	}
	if r.Removed || !strings.EqualFold(r.Site.ModelRevision, parts[1]) {
		return errRoomFrameChanged
	}
	if r.References == nil {
		r.References = map[string][]sitenav.Surface{}
	}
	cells := map[[3]int]sitenav.Surface{}
	for _, p := range append(r.References[serial], points...) {
		key := [3]int{int(math.Round(p.Position.X * 10)), int(math.Round(p.Position.Y * 10)), int(math.Round(p.Position.Z * 10))}
		if old, ok := cells[key]; ok && old.Stable && !p.Stable {
			continue
		}
		cells[key] = p
	}
	merged := make([]sitenav.Surface, 0, len(cells))
	for _, p := range cells {
		merged = append(merged, p)
	}
	sort.Slice(merged, func(i, j int) bool {
		a, b := merged[i].Position, merged[j].Position
		if a.X != b.X {
			return a.X < b.X
		}
		if a.Y != b.Y {
			return a.Y < b.Y
		}
		return a.Z < b.Z
	})
	if len(merged) > 3000 {
		sample := make([]sitenav.Surface, 3000)
		for i := range sample {
			sample[i] = merged[i*len(merged)/3000]
		}
		merged = sample
	}
	r.References[serial] = merged
	r.Revision++
	return s.write(r)
}

// withFrame prevents a room being removed between validation and committing an
// alignment for it. Camera metadata has its own independent CAS revision.
func (s *Store) withFrame(frame string, commit func() error) error {
	return s.withRoomFrame(frame, func(*cachedRoom) error { return commit() })
}

// The callback runs under Store.mu. Clone the cached room before changing it.
func (s *Store) withRoomFrame(frame string, use func(*cachedRoom) error) error {
	parts := strings.Split(frame, "/")
	if len(parts) != 2 {
		return errors.New("invalid room frame")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, err := s.roomSnapshot(parts[0])
	if err != nil {
		return err
	}
	if entry.room.Removed || !strings.EqualFold(entry.room.Site.ModelRevision, parts[1]) {
		return errors.New("room frame changed")
	}
	return use(entry)
}

// SaveWaypoint stores a user-named map destination without evicting other places.
func (s *Store) SaveWaypoint(frame, name string, waypoint RoomObject) error {
	return s.withFrame(frame, func() error {
		r, err := s.read(strings.Split(frame, "/")[0])
		if err != nil {
			return err
		}
		if r.Waypoints == nil {
			r.Waypoints = map[string]RoomObject{}
		}
		if _, exists := r.Waypoints[name]; !exists && len(r.Waypoints) >= 64 {
			return errors.New("this map already has 64 named destinations")
		}
		r.Waypoints[name] = waypoint
		r.Revision++
		return s.write(r)
	})
}

func validateScanPoints(c Contribution) error {
	if len(c.Source) == 0 || len(c.Source) > 200 || c.Sequence == 0 || len(c.Points) == 0 || len(c.Points) > 50000 {
		return errors.New("invalid contribution")
	}
	for _, p := range c.Points {
		for _, v := range []float64{p.X, p.Y, p.Z} {
			if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > 10000 {
				return errors.New("invalid point")
			}
		}
	}
	return nil
}
