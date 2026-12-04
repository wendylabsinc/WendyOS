// Package chairsurvey associates stationary chair detections within one Go2 survey.
package chairsurvey

import (
	"math"
	"strings"
	"time"
)

func Supports(query string) bool {
	words := strings.Fields(strings.ToLower(query))
	return len(words) > 0 && (words[len(words)-1] == "chair" || words[len(words)-1] == "chairs")
}

type Point struct {
	X float64 `json:"x"`
	Z float64 `json:"z"`
}

// Result describes only what was visible from the survey position. Positions,
// when present, are measured surface points in the named room revision.
type Result struct {
	Query     string    `json:"query"`
	SeenAt    time.Time `json:"seen_at"`
	Visible   int       `json:"visible"`
	Resolved  bool      `json:"resolved"`
	Frame     string    `json:"frame,omitempty"`
	Positions []Point   `json:"positions,omitempty"`
}

type View struct {
	SeenAt time.Time
	Frame  string
	// One entry per detection. A nil entry means depth was inconclusive.
	Positions []*Point
}

type track struct {
	samples []Point
}

type Survey struct {
	tracks      []track
	peak        int
	frame       string
	seenAt      time.Time
	unresolved  bool
	mixedFrames bool
}

// Use the captured robot odometry when unaligned. Never combine coordinate
// systems. Anchoring each track to all its samples prevents gradual drift
// across a row of similar chairs. Distances are between visible surfaces.
func (s *Survey) Observe(view View) {
	if !s.seenAt.IsZero() && s.frame != view.Frame {
		s.mixedFrames = true
	}
	if s.mixedFrames || (!s.seenAt.IsZero() && !view.SeenAt.After(s.seenAt)) {
		s.unresolved = true
	}
	s.seenAt, s.frame = view.SeenAt, view.Frame
	s.peak = max(s.peak, len(view.Positions))
	if s.unresolved {
		return
	}
	claimed := make([]bool, len(s.tracks))
	assignments := make([]int, len(view.Positions))
	for j, point := range view.Positions {
		if point == nil || !point.valid() {
			s.unresolved = true
			return
		}
		match, ok := s.match(*point)
		if !ok || match >= 0 && claimed[match] {
			s.unresolved = true
			return
		}
		assignments[j] = match
		if match >= 0 {
			claimed[match] = true
		}
	}
	// Compare every detection to the same prior tracks. Two chairs in one
	// exposure cannot match each other, regardless of detector output order.
	for j, match := range assignments {
		point := *view.Positions[j]
		if match < 0 {
			s.tracks = append(s.tracks, track{samples: []Point{point}})
		} else {
			s.tracks[match].samples = append(s.tracks[match].samples, point)
		}
	}
}

func (p Point) valid() bool {
	return !math.IsNaN(p.X) && !math.IsInf(p.X, 0) && !math.IsNaN(p.Z) && !math.IsInf(p.Z, 0)
}

// A new track needs separation from every prior sighting. A revisit needs
// agreement with every sample of one track and a margin over its neighbors.
func (s *Survey) match(point Point) (int, bool) {
	const agreement, separate, margin = .25, .75, .25 // metres
	best, bestNear, bestFar, other := -1, math.Inf(1), math.Inf(1), math.Inf(1)
	for i, track := range s.tracks {
		near, far := math.Inf(1), 0.
		for _, sample := range track.samples {
			d := math.Hypot(point.X-sample.X, point.Z-sample.Z)
			near, far = min(near, d), max(far, d)
		}
		if far <= agreement && far < bestFar {
			other = min(other, bestNear)
			best, bestNear, bestFar = i, near, far
		} else {
			other = min(other, near)
		}
	}
	if best < 0 {
		return -1, other > separate
	}
	return best, other-bestFar > margin
}

func (s *Survey) Result(query string) Result {
	r := Result{Query: query, SeenAt: s.seenAt, Frame: s.frame, Visible: s.peak}
	if s.mixedFrames {
		r.Frame = ""
	}
	if s.unresolved || s.seenAt.IsZero() {
		return r
	}
	r.Resolved, r.Visible = true, len(s.tracks)
	if r.Frame != "" {
		for _, t := range s.tracks {
			r.Positions = append(r.Positions, t.samples[len(t.samples)-1])
		}
	}
	return r
}

// Recall identifies the scope of a saved survey even when the lookup misses.
type Recall struct {
	Query      string  `json:"survey_query"`
	RoomFilter string  `json:"room_filter"`
	Room       string  `json:"room,omitempty"`
	Survey     *Result `json:"last_survey"`
}
