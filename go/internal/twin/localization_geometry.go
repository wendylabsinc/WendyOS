package twin

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// RoomLocalizationGeometry is the metric, Y-up semantic mesh exported by the
// existing room renderer. Captured robot hints, search policy and observations
// are never cached as architectural geometry.
type RoomLocalizationGeometry struct {
	ExcludedLandmarks *[]int                `json:"excludedLandmarks,omitempty"`
	Chairs            []sitenav.ChairVolume `json:"chairs"` // nil for rooms exported before chair volumes were available.
	Frame             string                `json:"frame"`
	Architecture      []float64             `json:"architecture"`
	Furniture         []float64             `json:"furniture,omitempty"`
}

func (s *Store) SaveLocalizationGeometry(input twinrobot.SiteFusionRequest) error {
	return s.saveRoomGeometry(input, nil)
}

func (s *Store) saveRoomGeometry(input twinrobot.SiteFusionRequest, excluded *[]int) error {
	if excluded != nil {
		for i, idx := range *excluded {
			if idx < 0 || idx >= 12000 || (i > 0 && idx <= (*excluded)[i-1]) {
				return errors.New("invalid excluded room landmark")
			}
		}
	}
	return s.withFrame(input.Frame, func() error {
		r, err := s.read(strings.Split(input.Frame, "/")[0])
		if err != nil {
			return err
		}
		input.Frame = r.Site.ID + "/" + r.Site.ModelRevision
		if old := r.LocalizationGeometry; old != nil && old.Frame == input.Frame {
			if input.Chairs == nil {
				input.Chairs = old.Chairs
			}
			if excluded == nil {
				excluded = old.ExcludedLandmarks
			}
			if (old.Chairs == nil) == (input.Chairs == nil) && slices.Equal(old.Chairs, input.Chairs) &&
				slices.Equal(old.Architecture, input.Architecture) && slices.Equal(old.Furniture, input.Furniture) &&
				(excluded == nil || old.ExcludedLandmarks != nil && slices.Equal(*excluded, *old.ExcludedLandmarks)) {
				return nil
			}
		}
		if err := twinrobot.ValidateSearchGeometry(input); err != nil {
			return err
		}
		r.LocalizationGeometry = &RoomLocalizationGeometry{Chairs: slices.Clone(input.Chairs), ExcludedLandmarks: excluded, Frame: input.Frame, Architecture: append([]float64(nil), input.Architecture...), Furniture: append([]float64(nil), input.Furniture...)}
		r.HasLocalizationGeometry = true
		r.Revision++
		return s.write(r)
	})
}

func (s *Server) localizationGeometry(w http.ResponseWriter, r *http.Request) {
	var input twinrobot.SiteFusionRequest
	if !decode(w, r, &input, 4<<20) {
		return
	}
	if !strings.EqualFold(strings.Split(input.Frame, "/")[0], r.PathValue("id")) {
		respond(w, nil, errors.New("room geometry frame does not match the requested room"))
		return
	}
	if err := s.Store.SaveLocalizationGeometry(input); err != nil {
		respond(w, nil, err)
		return
	}
	room, err := s.Store.Frame(input.Frame)
	respond(w, map[string]any{"frame": input.Frame, "hasLocalizationGeometry": true, "revision": room.Revision}, err)
}
