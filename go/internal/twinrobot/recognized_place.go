package twinrobot

import "time"

type CameraPlacePosition struct {
	Frame    string
	X, Z     float64
	Captured time.Time
}

func (r *SiteRobot) placeInViewLocked(view *ObjectView, owned bool) (CameraPlacePosition, bool) {
	if r.frame == "" || r.validateObjectViewLocked(view, owned) != nil {
		return CameraPlacePosition{}, false
	}
	p := view.alignment.ToSite(view.pose.Position)
	if !p.Valid() {
		return CameraPlacePosition{}, false
	}
	return CameraPlacePosition{Frame: view.frame, X: p.X, Z: -p.Y, Captured: view.at}, true
}

func (r *SiteRobot) PlaceInObjectView(view *ObjectView) (CameraPlacePosition, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.placeInViewLocked(view, false)
}

func (o *LocalizationSearchOwner) PlaceInSearchView(view *SearchCameraView) (CameraPlacePosition, bool) {
	r := o.robot
	r.mu.Lock()
	defer r.mu.Unlock()
	if o.checkSearchCameraViewLocked(view) != nil || view.localizationOnly {
		return CameraPlacePosition{}, false
	}
	return r.placeInViewLocked(view.object, true)
}
