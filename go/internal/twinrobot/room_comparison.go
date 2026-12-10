package twinrobot

import (
	"context"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func (q SiteFusionRequest) Frames() []string {
	frames := []string{q.Frame}
	for _, r := range q.Alternatives {
		frames = append(frames, r.Frame)
	}
	return frames
}
func (q SiteFusionRequest) ContainsFrame(frame string) bool {
	if q.Frame == frame {
		return true
	}
	for _, r := range q.Alternatives {
		if r.Frame == frame {
			return true
		}
	}
	return false
}

type registeredRoom struct {
	request SiteFusionRequest
	model   sitenav.LayeredRoom
	fits    []sitenav.RegistrationFit
}

// Every map receives the same scan, pose and measured floor. A missing result
// (including a compute timeout) cannot count as evidence against that map.
func (r *SiteRobot) registerRoomSet(ctx context.Context, q SiteFusionRequest, observation sitenav.RegistrationInput) (registeredRoom, float64, error) {
	rooms := make([]registeredRoom, 0, 1+len(q.Alternatives))
	candidates := append([]SiteFusionRequest{q}, q.Alternatives...)
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return registeredRoom{}, 0, err
		}
		model := candidate.preparedModel
		if model == nil {
			loaded, err := candidate.layeredRoom(&r.geometryCache)
			if err != nil {
				return registeredRoom{}, 0, err
			}
			model = &loaded
		}
		input := observation
		input.Reference = candidate.Reference
		if input.Visual != nil && input.Visual.Frame != "" && input.Visual.Frame != candidate.Frame {
			input.Visual = nil
		}
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		fits, err := sitenav.RegisterSurfaces(attempt, *model, input)
		cancel()
		if err != nil {
			return registeredRoom{}, 0, err
		}
		rooms = append(rooms, registeredRoom{candidate, *model, fits})
	}
	best, rival := bestRoomFit(rooms)
	return rooms[best], rival, nil
}

// Compare only plausible registrations. Near-equal fits in distinct map
// frames compete even if their local position coordinates happen to agree.
func bestRoomFit(rooms []registeredRoom) (int, float64) {
	best := 0
	bestValid, bestPlausible := math.Inf(1), math.Inf(1)
	plausible := make([]float64, len(rooms))
	for i, r := range rooms {
		plausible[i] = math.Inf(1)
		for _, fit := range r.fits {
			if fit.Valid && fit.Cost < bestValid {
				best, bestValid = i, fit.Cost
			}
			if fit.Valid || fit.Plausible {
				plausible[i] = math.Min(plausible[i], fit.Cost)
				if math.IsInf(bestValid, 1) && fit.Cost < bestPlausible {
					best, bestPlausible = i, fit.Cost
				}
			}
		}
	}
	rival := math.Inf(1)
	for i, cost := range plausible {
		if i != best {
			rival = math.Min(rival, cost)
		}
	}
	return best, rival
}

// Prepare the gateway-selected models once per search. Each settled view can
// then reuse the geometry for every room within its own registration budget.
func (q *SiteFusionRequest) PrepareGeometry() error {
	model, err := q.layeredRoom(nil)
	if err != nil {
		return err
	}
	q.preparedModel = &model
	for i := range q.Alternatives {
		if err := q.Alternatives[i].PrepareGeometry(); err != nil {
			return err
		}
	}
	return nil
}

func (q SiteFusionRequest) layeredRoom(cache *layeredGeometryCache) (sitenav.LayeredRoom, error) {
	var model sitenav.LayeredRoom
	a, err := fusionTriangles(q.Architecture)
	if err != nil {
		return model, err
	}
	f, err := fusionTriangles(q.Furniture)
	if err != nil {
		return model, err
	}
	if cache == nil {
		model, err = sitenav.NewLayeredRoom(a, f)
	} else {
		model, err = cache.load(a, f)
	}
	if err != nil {
		return model, err
	}
	return model.WithChairs(q.Chairs)
}
