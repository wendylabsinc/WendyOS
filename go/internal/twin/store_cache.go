package twin

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"unsafe"
)

// Cache only persisted JSON, never model assets, images or robot observations
// outside the room state. All access occurs under Store.mu. Readers receive
// detached values; private snapshots are immutable except derived floor tiles.
const roomCacheMaxEntries = 8
const roomCacheMaxBytes int64 = 32 << 20

type cachedRoom struct {
	poseModelHash   string
	poseModelInfo   os.FileInfo
	poseModelChange [2]int64
	room            Room
	info            os.FileInfo
	change          [2]int64
	used            uint64
	bytes           int64
	floor           []Point
	floorReady      bool
	gzipState       []byte
}

func (s *Store) forgetRoom(id string) {
	id = strings.ToLower(id)
	if old := s.rooms[id]; old != nil {
		s.roomBytes -= old.bytes
		delete(s.rooms, id)
	}
}
func (s *Store) trimRooms() {
	for len(s.rooms) > roomCacheMaxEntries || s.roomBytes > roomCacheMaxBytes {
		oldest := ""
		var tick uint64
		for id, entry := range s.rooms {
			if oldest == "" || entry.used < tick {
				oldest, tick = id, entry.used
			}
		}
		s.forgetRoom(oldest)
	}
}
func (s *Store) roomSnapshot(id string) (*cachedRoom, error) {
	path, err := s.path(id, ".json")
	if err != nil {
		return nil, err
	}
	id = strings.ToLower(id)
	info, err := os.Stat(path)
	if err != nil {
		s.forgetRoom(id)
		return nil, err
	}
	change, hasChange := roomFileChange(info)
	s.roomTick++
	if old := s.rooms[id]; old != nil && hasChange && old.change == change && os.SameFile(old.info, info) && old.info.Size() == info.Size() && old.info.ModTime().Equal(info.ModTime()) {
		old.used = s.roomTick
		return old, nil
	}
	s.forgetRoom(id)
	bytes, info, err := readRoomSnapshot(path)
	if err != nil {
		return nil, err
	}
	change, hasChange = roomFileChange(info)
	var record storedRoom
	if err = json.Unmarshal(bytes, &record); err != nil {
		return nil, err
	}
	room := record.Room
	room.siteEditRevision = record.SiteEditRevision
	if room.siteEditRevision == 0 {
		// Earlier versions stored only the total room revision.
		room.siteEditRevision = room.Revision
	}
	entry := &cachedRoom{room: room, info: info, change: change, used: s.roomTick, bytes: roomRetainedBytes(room)}
	if hasChange && entry.bytes <= roomCacheMaxBytes {
		if s.rooms == nil {
			s.rooms = make(map[string]*cachedRoom)
		}
		s.rooms[id] = entry
		s.roomBytes += entry.bytes
		s.trimRooms()
	}
	return entry, nil
}
func (s *Store) roomFloor(id string, entry *cachedRoom) []Point {
	if !entry.floorReady {
		entry.floor = FloorTiles(entry.room.Points)
		entry.floorReady = true
		added := int64(cap(entry.floor)) * int64(unsafe.Sizeof(Point{}))
		entry.bytes += added
		if s.rooms[strings.ToLower(id)] == entry {
			s.roomBytes += added
			s.trimRooms()
		}
	}
	return entry.floor
}

func cloneRoom(room Room) Room {
	room.PreviousModelRevisions = slices.Clone(room.PreviousModelRevisions)
	if location := room.Site.CaptureLocation; location != nil {
		copy := slices.Clone(*location)
		room.Site.CaptureLocation = &copy
	}
	room.Site.Cameras = slices.Clone(room.Site.Cameras)
	for i := range room.Site.Cameras {
		room.Site.Cameras[i] = slices.Clone(room.Site.Cameras[i])
	}
	room.Model = slices.Clone(room.Model)
	room.VisualMap = slices.Clone(room.VisualMap)
	room.Points = slices.Clone(room.Points)
	room.LegacyPoints = slices.Clone(room.LegacyPoints)
	room.FloorTiles = slices.Clone(room.FloorTiles)
	room.PointLayers = maps.Clone(room.PointLayers)
	for name, points := range room.PointLayers {
		room.PointLayers[name] = slices.Clone(points)
	}
	room.References = maps.Clone(room.References)
	for serial, points := range room.References {
		room.References[serial] = slices.Clone(points)
	}
	room.Sources = maps.Clone(room.Sources)
	room.Objects = maps.Clone(room.Objects)
	room.Surveys = maps.Clone(room.Surveys)
	for key, survey := range room.Surveys {
		survey.Positions = slices.Clone(survey.Positions)
		room.Surveys[key] = survey
	}
	room.Waypoints = maps.Clone(room.Waypoints)
	room.RecognizedPlaces = maps.Clone(room.RecognizedPlaces)
	for label, places := range room.RecognizedPlaces {
		room.RecognizedPlaces[label] = slices.Clone(places)
	}
	if geometry := room.LocalizationGeometry; geometry != nil {
		copy := *geometry
		if geometry.ExcludedLandmarks != nil {
			excluded := slices.Clone(*geometry.ExcludedLandmarks)
			copy.ExcludedLandmarks = &excluded
		}
		copy.Architecture = slices.Clone(geometry.Architecture)
		copy.Chairs = slices.Clone(geometry.Chairs)
		copy.Furniture = slices.Clone(geometry.Furniture)
		room.LocalizationGeometry = &copy
	}
	return room
}
func roomListItem(room Room) Room {
	room.Model = nil
	room.VisualMap = nil
	room.Points = nil
	room.PointLayers = nil
	room.LegacyPoints = nil
	room.References = nil
	room.LocalizationGeometry = nil
	room.Sources = nil
	return cloneRoom(room)
}

// Count backing-array capacity, keys and conservative map-entry overhead. The
// cache is also entry-bounded so tiny rooms cannot retain unbounded metadata.
func roomRetainedBytes(room Room) int64 {
	n := int64(2048) + int64(unsafe.Sizeof(cachedRoom{})) + int64(len(room.Site.ID)+len(room.Site.Name)+len(room.Site.ModelRevision))
	n += int64(cap(room.PreviousModelRevisions)) * int64(unsafe.Sizeof(""))
	for _, revision := range room.PreviousModelRevisions {
		n += int64(len(revision))
	}
	n += int64(cap(room.Model) + cap(room.VisualMap))
	if location := room.Site.CaptureLocation; location != nil {
		n += int64(cap(*location))
	}
	n += int64(cap(room.Site.Cameras)) * int64(unsafe.Sizeof(json.RawMessage{}))
	for _, camera := range room.Site.Cameras {
		n += int64(cap(camera))
	}
	pointBytes := func(points []Point) int64 { return int64(cap(points)) * int64(unsafe.Sizeof(Point{})) }
	n += pointBytes(room.Points) + pointBytes(room.FloorTiles) + pointBytes(room.LegacyPoints)
	for key, points := range room.PointLayers {
		n += int64(len(key)+128) + pointBytes(points)
	}
	for key, points := range room.References {
		n += int64(len(key)+128) + int64(cap(points))*int64(unsafe.Sizeof(points[0]))
	}
	for key := range room.Sources {
		n += int64(len(key) + 128)
	}
	for key, survey := range room.Surveys {
		n += int64(len(key)+128+len(survey.Query)+len(survey.Frame)) + int64(cap(survey.Positions))*int64(unsafe.Sizeof(survey.Positions[0]))
	}
	for key := range room.Objects {
		n += int64(len(key) + 128)
	}
	for key := range room.Waypoints {
		n += int64(len(key) + 128)
	}
	for label, places := range room.RecognizedPlaces {
		n += int64(len(label)+128) + int64(cap(places))*int64(unsafe.Sizeof(RoomObject{}))
	}
	if geometry := room.LocalizationGeometry; geometry != nil {
		if geometry.ExcludedLandmarks != nil {
			n += int64(cap(*geometry.ExcludedLandmarks)) * int64(unsafe.Sizeof(int(0)))
		}
		n += int64(unsafe.Sizeof(*geometry)) + int64(len(geometry.Frame)) + int64(cap(geometry.Architecture)+cap(geometry.Furniture))*8
	}
	return n
}

// Bind the decoded bytes to the opened file, not to a path that another
// process may have atomically replaced between stat and open.
func readRoomSnapshot(path string) ([]byte, os.FileInfo, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	size := before.Size()
	if size < 0 || uint64(size) >= uint64(^uint(0)>>1) {
		return nil, nil, errors.New("room file is too large")
	}
	// One extra byte proves EOF without geometric read-buffer growth.
	data := make([]byte, int(size)+1)
	n, readErr := io.ReadFull(file, data)
	if readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		if readErr != nil {
			return nil, nil, readErr
		}
		return nil, nil, errors.New("room grew while being read; refresh before retrying")
	}
	if int64(n) != size {
		return nil, nil, errors.New("room changed while being read; refresh before retrying")
	}
	data = data[:n]
	after, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	beforeChange, _ := roomFileChange(before)
	afterChange, _ := roomFileChange(after)
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || beforeChange != afterChange {
		return nil, nil, errors.New("room changed while being read; refresh before retrying")
	}
	return data, after, nil
}
