package twin

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// Keep the first measured viewpoint. Updating its position on each observation
// could move a destination across the room or around a wall over time.
func (s *Store) SaveRecognizedPlace(frame, label string, at RoomObject) error {
	label = unitree.CanonicalPlaceLabel(label)
	point := sitenav.Point{X: at.X, Y: -at.Z}
	if label == "" || !point.Valid() || at.SeenUnix <= 0 {
		return errors.New("invalid recognized place or map pose")
	}
	return s.withRoomFrame(frame, func(entry *cachedRoom) error {
		for _, place := range entry.room.RecognizedPlaces[label] {
			if math.Hypot(place.X-at.X, place.Z-at.Z) <= 2 {
				return nil
			}
		}
		count := 0
		for _, places := range entry.room.RecognizedPlaces {
			count += len(places)
		}
		if count >= 64 {
			return errors.New("this map already has 64 recognized places")
		}
		r := cloneRoom(entry.room)
		if r.RecognizedPlaces == nil {
			r.RecognizedPlaces = make(map[string][]RoomObject)
		}
		r.RecognizedPlaces[label] = append(r.RecognizedPlaces[label], at)
		r.Revision++
		return s.write(r)
	})
}

// Multiple observations far apart can share a label. Give each such viewpoint
// a stable name that can be passed back to go_to after the user selects it.
func (r Room) recognizedDestinations() map[string]RoomObject {
	names := make(map[string]RoomObject)
	explicit := make(map[string]bool, len(r.Waypoints))
	for name := range r.Waypoints {
		explicit[strings.ToLower(name)] = true
	}
	for label, places := range r.RecognizedPlaces {
		for i, place := range places {
			name := label
			if len(places) > 1 {
				name += " " + strconv.Itoa(i+1)
			}
			if !explicit[name] {
				names[name] = place
			}
		}
	}
	return names
}

func (r Room) namedWaypoint(name string) (string, RoomObject, error) {
	var match string
	var target RoomObject
	for label, place := range r.Waypoints {
		if strings.EqualFold(label, name) {
			if match != "" {
				return "", target, errors.New("That destination name is ambiguous.")
			}
			match, target = label, place
		}
	}
	return match, target, nil
}

func (r Room) recognizedDestination(name string) (RoomObject, error) {
	key := strings.ToLower(name)
	if len(r.RecognizedPlaces[key]) > 1 {
		return RoomObject{}, fmt.Errorf("Several viewpoints are labeled %s. Choose a numbered destination from robot_status.", key)
	}
	place, ok := r.recognizedDestinations()[key]
	if !ok {
		return RoomObject{}, fmt.Errorf("No saved destination named %s. Use robot_status to list destinations, or remember a current position first.", name)
	}
	return place, nil
}
