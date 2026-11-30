package twinrobot

import (
	"errors"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/chairsurvey"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// ObjectSearchProgress describes observation and bounded exploration, never a
// model-generated destination. Visual detection alone cannot authorize approach.
type ObjectSearchProgress struct {
	Survey *chairsurvey.Result `json:"survey,omitempty"`
	// Verified simultaneous matches per stationary view during a count survey.
	Counts     []int      `json:"counts,omitempty"`
	Query      string     `json:"query"`
	ViewID     string     `json:"view_id,omitempty"`
	Views      int        `json:"views"`
	Turns      int        `json:"turns"`
	Viewpoints int        `json:"viewpoints"`
	Seen       bool       `json:"seen"`
	Navigable  bool       `json:"navigable"`
	Box        [4]float64 `json:"box,omitempty"`
}

// SearchCameraView is immutable evidence owned by this controller generation.
// An aligned view also retains geometry for saving a measured object sighting.
type SearchCameraView struct {
	captured          time.Time
	pose              sitenav.Pose
	generation, epoch uint64
	localizationOnly  bool
	object            *ObjectView
}

func (o *LocalizationSearchOwner) SearchCameraView(received int64, after time.Time) (*SearchCameraView, error) {
	return o.searchCameraView(received, after, false)
}

// A stationary localization frame needs fresh paired measurements. Floor
// clearance is checked independently before every movement.
func (o *LocalizationSearchOwner) LocalizationCameraView(received int64, after time.Time) (*SearchCameraView, error) {
	return o.searchCameraView(received, after, true)
}

func (o *LocalizationSearchOwner) searchCameraView(received int64, after time.Time, localizationOnly bool) (*SearchCameraView, error) {
	r := o.robot
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := o.checkLocked(true); err != nil {
		return nil, err
	}
	return r.searchCameraViewLocked(received, after, localizationOnly, o.generation)
}

func (r *SiteRobot) searchCameraViewLocked(received int64, after time.Time, localizationOnly bool, generation uint64) (*SearchCameraView, error) {
	now := time.Now()
	at := time.Unix(0, received).Add(-r.observed.ClockOffset)
	if !at.After(after) || now.Sub(at) > 3*time.Second || now.Sub(at) < -50*time.Millisecond {
		return nil, errors.New("search camera frame is not fresh after the requested stationary view")
	}
	pose := r.observed.Pose
	for _, p := range r.poseHistory {
		if math.Abs(p.Received.Sub(at).Seconds()) < math.Abs(pose.Received.Sub(at).Seconds()) {
			pose = p
		}
	}
	if math.Abs(pose.Received.Sub(at).Seconds()) > .15 || math.Abs(r.observed.CloudAt.Sub(at).Seconds()) > .75 {
		return nil, errors.New("search frame has no receipt-time-matched odometry and LiDAR")
	}
	view := &SearchCameraView{captured: at, pose: pose, generation: generation, epoch: r.poseEpoch, localizationOnly: localizationOnly}
	if err := r.checkCameraPoseLocked(view, generation); err != nil {
		return nil, err
	}
	if !localizationOnly {
		view.object = r.objectViewLocked(at, pose)
	}
	return view, nil
}
func (o *LocalizationSearchOwner) checkSearchCameraViewLocked(view *SearchCameraView) error {
	if err := o.checkLocked(true); err != nil {
		return err
	}
	return o.robot.checkCameraPoseLocked(view, o.generation)
}

func (r *SiteRobot) checkCameraPoseLocked(view *SearchCameraView, generation uint64) error {
	if view == nil || view.generation != generation || view.epoch != r.poseEpoch {
		return errors.New("camera view belongs to another robot search")
	}
	ready := r.observed.Ready
	if view.localizationOnly {
		ready = r.observed.MeasurementsReady
	}
	if err := ready(time.Now()); err != nil {
		return err
	}
	p := r.observed.Pose
	if p.Position.Distance(view.pose.Position) > .03 || math.Abs(p.Height-view.pose.Height) > .03 || math.Abs(math.Remainder(p.Yaw-view.pose.Yaw, 2*math.Pi)) > .03 || math.Abs(p.Roll-view.pose.Roll) > .03 || math.Abs(p.Pitch-view.pose.Pitch) > .03 {
		return errors.New("Go2 moved after the search camera frame; its sighting is not current")
	}
	return nil
}
func (o *LocalizationSearchOwner) CheckSearchCameraView(view *SearchCameraView) error {
	o.robot.mu.Lock()
	defer o.robot.mu.Unlock()
	return o.checkSearchCameraViewLocked(view)
}

// MeasureSurveyView retains the search reservation across the entire scan.
// A room alignment is only needed for persistent positions. Within a survey
// the owner's pose epoch binds the observations to the same odometry frame.
func (o *LocalizationSearchOwner) MeasureSurveyView(view *SearchCameraView, boxes [][4]float64) (chairsurvey.View, error) {
	r := o.robot
	r.mu.Lock()
	if err := o.checkSearchCameraViewLocked(view); err != nil {
		r.mu.Unlock()
		return chairsurvey.View{}, err
	}
	v := view.object
	if v == nil || v.frame != r.frame || v.alignment != r.alignment {
		r.mu.Unlock()
		return chairsurvey.View{}, errors.New("survey coordinate frame changed")
	}
	pose := r.observed.Pose
	current := objectSamples(r.observed)
	r.mu.Unlock()
	// Projection can visit the full cloud per chair. Stop can take the lock
	// throughout inference and projection; recheck ownership before publish.
	out := chairsurvey.View{SeenAt: view.captured.UTC(), Frame: v.frame, Positions: make([]*chairsurvey.Point, len(boxes))}
	for i, box := range boxes {
		point, _, err := corroboratedObject(v, current, pose, box, chairSurveySurface)
		if err != nil {
			continue
		}
		if v.frame != "" {
			point = v.alignment.ToSite(point)
		}
		out.Positions[i] = &chairsurvey.Point{X: point.X, Z: -point.Y}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if v.frame != r.frame || v.alignment != r.alignment {
		return chairsurvey.View{}, errors.New("survey coordinate frame changed")
	}
	return out, o.checkSearchCameraViewLocked(view)
}

// FinishSearchCameraView linearizes a sighting against Stop/newer operators.
// Successful completion releases only this stationary owner's reservation.
func (o *LocalizationSearchOwner) FinishSearchCameraView(view *SearchCameraView, box [4]float64) (ObjectTarget, error) {
	r := o.robot
	r.mu.Lock()
	if err := o.checkSearchCameraViewLocked(view); err != nil {
		r.mu.Unlock()
		return ObjectTarget{}, err
	}
	if view.localizationOnly {
		r.mu.Unlock()
		return ObjectTarget{}, errors.New("localization camera evidence cannot complete an object sighting")
	}
	// A visual match still completes a search when its range is unknown.
	_, target, _ := r.measureObjectViewLocked(view.object, box, true)
	r.intentActive = false
	o.closed = true
	r.mu.Unlock()
	o.cancel()
	return target, nil
}

// CapturedAt is the validated frame receipt time in the controller clock.
func (v *SearchCameraView) CapturedAt() time.Time { return v.captured }
