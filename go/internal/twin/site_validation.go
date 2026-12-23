package twin

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
)

func validateSite(site Site) error {
	if !validID(site.ID) || !validID(site.ModelRevision) || site.Version != 1 || strings.TrimSpace(site.Name) == "" || len(site.Name) > 800 || site.MetresPerModelUnit <= 0 || site.MetresPerModelUnit > 1000 || math.IsNaN(site.MetresPerModelUnit) || len(site.Cameras) > 256 {
		return errors.New("invalid site")
	}
	if site.CaptureLocation != nil {
		if err := validateCaptureLocation(*site.CaptureLocation); err != nil {
			return err
		}
	}
	ids, sources := map[string]bool{}, map[string]bool{}
	for _, raw := range site.Cameras {
		var camera struct {
			ID        string `json:"id"`
			GatewayID string `json:"gatewayID"`
			SourceID  string `json:"sourceID"`
			Name      string `json:"name"`
			Position  *Point `json:"position"`
		}
		if e := json.Unmarshal(raw, &camera); e != nil {
			return e
		}
		key := camera.GatewayID + "\x00" + camera.SourceID
		if !validID(camera.ID) || camera.GatewayID == "" || len(camera.GatewayID) > 1024 || camera.SourceID == "" || len(camera.SourceID) > 1024 || len(camera.Name) > 800 || ids[strings.ToLower(camera.ID)] || sources[key] {
			return errors.New("invalid camera")
		}
		ids[strings.ToLower(camera.ID)] = true
		sources[key] = true
		if camera.Position != nil {
			for _, v := range []float64{camera.Position.X, camera.Position.Y, camera.Position.Z} {
				if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > 1e6 {
					return errors.New("invalid camera position")
				}
			}
		}
	}
	return nil
}

// The Apple archive uses the same optional readings as the room API. A missing
// coordinate or heading is distinct from a measured zero at Greenwich or north.
func validateCaptureLocation(raw json.RawMessage) error {
	var location struct {
		Position *struct {
			Latitude                  *float64 `json:"latitude"`
			Longitude                 *float64 `json:"longitude"`
			HorizontalAccuracyMeters  *float64 `json:"horizontalAccuracyMeters"`
			TimestampUnixMilliseconds int64    `json:"timestampUnixMilliseconds"`
		} `json:"position"`
		Heading *struct {
			Degrees                   *float64 `json:"degrees"`
			Reference                 string   `json:"reference"`
			AccuracyDegrees           *float64 `json:"accuracyDegrees"`
			TimestampUnixMilliseconds int64    `json:"timestampUnixMilliseconds"`
		} `json:"heading"`
	}
	if len(raw) > 4096 || json.Unmarshal(raw, &location) != nil || (location.Position == nil && location.Heading == nil) {
		return errors.New("invalid capture location")
	}
	if p := location.Position; p != nil {
		if p.Latitude == nil || math.Abs(*p.Latitude) > 90 || p.Longitude == nil || math.Abs(*p.Longitude) > 180 ||
			p.HorizontalAccuracyMeters == nil || *p.HorizontalAccuracyMeters < 0 || p.TimestampUnixMilliseconds <= 0 {
			return errors.New("invalid capture position")
		}
	}
	if h := location.Heading; h != nil {
		if h.Degrees == nil || *h.Degrees < 0 || *h.Degrees >= 360 || (h.Reference != "trueNorth" && h.Reference != "magneticNorth") ||
			h.AccuracyDegrees == nil || *h.AccuracyDegrees < 0 || h.TimestampUnixMilliseconds <= 0 {
			return errors.New("invalid capture heading")
		}
	}
	return nil
}
