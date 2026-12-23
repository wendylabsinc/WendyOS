package twinrobot

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"math"
	"os"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

type SiteFusionRequest struct {
	GatewayConfirms bool `json:"-"`
	// PreviewOnly keeps an interrupted desktop search matching without issuing commands.
	PreviewOnly   bool `json:"-"`
	preparedModel *sitenav.LayeredRoom
	Alternatives  []SiteFusionRequest   `json:"-"`
	Explore       bool                  `json:"explore,omitempty"`
	Frame         string                `json:"frame"`
	Architecture  []float64             `json:"architecture"`
	Chairs        []sitenav.ChairVolume `json:"chairs"`
	Furniture     []float64             `json:"furniture"`
	Visual        *sitenav.VisualHint   `json:"visual"`
	Reference     []sitenav.Surface     `json:"reference"`
}
type SiteScanPoint struct {
	X, Y, Z float64
	Class   int
}

// ScanAgeMS uses the accepted scan clock. With arrival timing, scan-to-pose
// skew compares receipt times because the firmware rounds scan capture times.
type LocalizationSampleTiming struct {
	PoseArrivalAgeMS *float64 `json:"poseArrivalAgeMS"`
	PoseCaptureAgeMS *float64 `json:"poseCaptureAgeMS"`
	ScanAgeMS        *float64 `json:"scanAgeMS"`
	ScanMinusPoseMS  *float64 `json:"scanMinusLatestPoseMS"`
	ArrivalTiming    bool     `json:"arrivalTiming"`
}

func localizationSampleTiming(p sitenav.Pose, scan time.Time, arrival bool, now time.Time) LocalizationSampleTiming {
	pose := p.Captured
	if arrival {
		pose = p.Received
	}
	var skew *float64
	if !scan.IsZero() {
		skew = observationAgeMS(pose, scan)
	}
	return LocalizationSampleTiming{
		PoseArrivalAgeMS: observationAgeMS(p.Received, now),
		PoseCaptureAgeMS: observationAgeMS(p.Captured, now),
		ScanAgeMS:        observationAgeMS(scan, now),
		ScanMinusPoseMS:  skew,
		ArrivalTiming:    arrival,
	}
}

type LocalizationMatchTiming struct {
	Before         LocalizationSampleTiming  `json:"before"`
	After          *LocalizationSampleTiming `json:"after,omitempty"`
	RegistrationMS *float64                  `json:"registrationMS,omitempty"`
}

type SiteFusionReport struct {
	ConfirmedFrame      string `json:"confirmedFrame,omitempty"`
	RequestConfirmation bool   `json:"requestConfirmation,omitempty"`
	// Predicted differences between competing poses looking ahead, left, and
	// right by one nominal search turn. These only guide the current search.
	LookScores             []float64                `json:"-"`
	Frame                  string                   `json:"frame,omitempty"`
	Timing                 *LocalizationMatchTiming `json:"timing,omitempty"`
	Message                string                   `json:"message"`
	Candidates             []SiteRobotCandidate     `json:"candidates"`
	Tracking               sitenav.TrackingResult   `json:"tracking"`
	Overlay                []SiteScanPoint          `json:"overlay"`
	Reference              []sitenav.Surface        `json:"reference"`
	Accepted, Rejected     int
	VisualUsed             bool   `json:"visualUsed"`
	WaitingForObservations bool   `json:"waitingForObservations"`
	ObservationRevision    uint64 `json:"observationRevision"`
	PoseCapturedUnixNanos  int64  `json:"poseCapturedUnixNanos,omitempty"`
	DeclaredUnixNanos      int64  `json:"declaredUnixNanos,omitempty"`
}

// A viewer can acknowledge this candidate while it still owns the live session.
func (r SiteFusionReport) HasUniqueFit() bool {
	i := r.Tracking.Selected
	return !r.WaitingForObservations && len(r.Candidates) == 1 && i >= 0 && i < len(r.Tracking.Fits) && r.Tracking.Fits[i].Valid
}

func fusionTriangles(values []float64) ([]sitenav.Triangle, error) {
	if len(values)%9 != 0 || len(values) > 90000 {
		return nil, errors.New("Unsupported localization geometry.")
	}
	mesh := make([]sitenav.Triangle, len(values)/9)
	for i := range mesh {
		for j := range mesh[i] {
			k := i*9 + j*3
			mesh[i][j] = sitenav.Vertex{X: values[k], Y: values[k+1], Z: values[k+2]}
		}
	}
	return mesh, nil
}

// FuseLocalization binds all evidence to the live handle, model revision and
// odometry epoch. It produces a preview only, never a movement command.
func (r *SiteRobot) FuseLocalization(sequence uint64, request SiteFusionRequest) (SiteFusionReport, error) {
	return r.fuseLocalization(sequence, request, nil)
}

func (r *SiteRobot) fuseLocalization(sequence uint64, request SiteFusionRequest, passive *passiveLocalizationRequest) (SiteFusionReport, error) {
	return r.fuseLocalizationOwned(sequence, request, passive, nil)
}

func (r *SiteRobot) fuseLocalizationOwned(sequence uint64, request SiteFusionRequest, passive *passiveLocalizationRequest, owner *LocalizationSearchOwner) (report SiteFusionReport, err error) {
	if len(request.Frame) == 0 || len(request.Frame) > 200 || len(request.Reference) > 3000 {
		return report, errors.New("Invalid localization request.")
	}
	if len(request.Architecture)%9 != 0 || len(request.Furniture)%9 != 0 || len(request.Architecture) > 90000 || len(request.Furniture) > 90000 {
		return report, errors.New("Unsupported localization geometry.")
	}
	r.mu.Lock()
	if owner != nil {
		if err := owner.nextLocked(sequence, true); err != nil {
			r.mu.Unlock()
			return report, err
		}
		owner.matchLogical = sequence
		owner.matchToken++
		sequence = owner.matchToken
	}
	if passive != nil {
		if err := r.passiveLocalizationReadyLocked(passive.ctx); err != nil {
			r.mu.Unlock()
			return report, err
		}
		if r.commandSequence >= ^uint64(0)-1 {
			r.mu.Unlock()
			return report, errors.New("Robot command sequence is exhausted.")
		}
		sequence = r.commandSequence + 1
		passive.sequence, passive.generation, passive.epoch = sequence, r.intentGeneration, r.poseEpoch
	}
	if owner == nil && sequence <= r.commandSequence || r.closed || r.ctx.Err() != nil {
		r.mu.Unlock()
		return report, errors.New("This localization request is no longer active.")
	}
	if r.intentActive && owner == nil {
		r.mu.Unlock()
		return report, errChatLocalizationBusy
	}
	if owner == nil {
		r.commandSequence = sequence
	}
	previewOnly := request.PreviewOnly
	if previewOnly {
		if r.moving {
			r.mu.Unlock()
			return report, errors.New("Waiting for a stationary view to match.")
		}
	} else if r.moving || r.stopUnconfirmed {
		if err = r.stopLocked(); err != nil {
			r.mu.Unlock()
			return report, err
		}
	}
	r.localizations = nil
	r.preview = nil
	measurementsReady, surfaceReady := r.observed.MeasurementsReady, r.observed.SurfaceReady
	if passive != nil {
		measurementsReady, surfaceReady = r.observed.IdleMeasurementsReady, r.observed.IdleSurfaceReady
	}
	before := time.Now()
	inputPose, inputScan, arrival := r.observed.Pose, r.observed.CloudAt, r.observed.UsingArrivalTime
	timing := &LocalizationMatchTiming{Before: localizationSampleTiming(inputPose, inputScan, arrival, before)}
	report.Timing = timing
	defer func() {
		// Readiness failures return a separate, empty candidate report.
		report.Timing = timing
		if owner != nil || os.Getenv("WENDY_LOCALIZATION_DIAGNOSTICS") == "1" {
			data, _ := json.Marshal(timing)
			log.Printf("localization timing frame=%q match=%d timing=%s reason=%q error=%v", request.Frame, sequence, data, report.Message, err)
		}
	}()
	if err = measurementsReady(before); err != nil {
		r.mu.Unlock()
		return waitingForFusionObservations(err), nil
	}
	if err = surfaceReady(time.Now()); err != nil {
		r.mu.Unlock()
		return report, err
	}
	pose, cloud, epoch := r.observed.Pose, r.observed.Surfaces, r.poseEpoch
	report.ObservationRevision = r.observed.LocalizationRevision()
	input := sitenav.RegistrationInput{Cloud: cloud, Pose: pose, ClearFloor: r.observed.Grid.ObservedClearFloor(), Obstacles: r.observed.Grid.LocalizationObstacles(), Reference: request.Reference}
	input.Visual = pairedVisualHint(request.Visual, r.poseHistory, pose, time.Now())
	report.VisualUsed = input.Visual != nil

	r.mu.Unlock()
	parent := r.ctx
	if passive != nil {
		parent = passive.ctx
	}
	if owner != nil {
		parent = owner.ctx
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stopRuntimeCancel := context.AfterFunc(r.ctx, cancel)
	defer stopRuntimeCancel()
	started := time.Now()
	timing.Before = localizationSampleTiming(inputPose, inputScan, arrival, started)
	matched, rivalCost, err := r.registerRoomSet(ctx, request, input)
	// Only compare predictions in one coordinate frame. A rival room with a
	// plausible fit needs more evidence before either map can guide a look.
	guidedLook := err == nil && request.Explore && math.IsInf(rivalCost, 1)
	if guidedLook {
		report.LookScores = sitenav.ScoreLocalizationHeadings(&matched.model, matched.fits, pose.Yaw, []float64{0, lookAngle, -lookAngle})
	}
	request, model, fits := matched.request, matched.model, matched.fits
	input.Reference = request.Reference
	if input.Visual != nil && input.Visual.Frame != "" && input.Visual.Frame != request.Frame {
		input.Visual = nil
	}
	report.VisualUsed = input.Visual != nil
	elapsedMS := time.Since(started).Seconds() * 1000
	timing.RegistrationMS = &elapsedMS
	r.mu.Lock()
	defer r.mu.Unlock()
	after := localizationSampleTiming(r.observed.Pose, r.observed.CloudAt, r.observed.UsingArrivalTime, time.Now())
	timing.After = &after
	if err != nil {
		return report, localizationMatchError(parent, r.ctx, err)
	}
	if owner != nil {
		if err := owner.checkLocked(true); err != nil {
			return report, err
		}
		if owner.matchToken != sequence || owner.logical != owner.matchLogical {
			return report, ErrLocalizationSearchSuperseded
		}
	}
	if passive != nil {
		if err := r.passiveLocalizationReadyLocked(passive.ctx); err != nil {
			return report, err
		}
		if r.intentGeneration != passive.generation {
			return report, errors.New("Passive localization was superseded by another robot command.")
		}
	}
	if r.intentActive && owner == nil {
		return report, errChatLocalizationBusy
	}
	if r.closed || r.ctx.Err() != nil || owner == nil && r.commandSequence != sequence || r.poseEpoch != epoch {
		return report, errors.New("This localization request was superseded.")
	}
	if err = measurementsReady(time.Now()); err != nil {
		return waitingForFusionObservations(err), nil
	}
	if err = surfaceReady(time.Now()); err != nil {
		return report, err
	}
	if !sameLocalizationPose(pose, r.observed.Pose) {
		return report, errors.New("Go2 moved during matching. Retrying with the new observations is required.")
	}
	// Waiting, failed, stale, or superseded passive matches must not erase
	// the motion fault. Only completed matching acknowledges that result.
	if !previewOnly {
		r.clearMotionFailureLocked()
	}
	if r.fusionFrame != request.Frame || r.fusionEpoch != epoch {
		r.fusionTracker = sitenav.PoseTracker{}
		r.fusionFrame = request.Frame
		r.fusionEpoch = epoch
	}
	r.roomTracking = &roomTracking{model: model, frame: request.Frame, epoch: epoch}
	report.Tracking = r.fusionTracker.Update(pose, cloud, fits, time.Now())
	// Use the cost of the pose the tracker would actually confirm, including
	// its history, rather than the cheapest hypothesis in this room.
	if i := report.Tracking.Selected; i >= 0 && sitenav.CompetingFit(report.Tracking.Fits[i].Cost, rivalCost) {
		report.Tracking.Selected = -1
		report.Tracking.Message = "More than one saved room fits this view. I don't know where I am."
	}
	report.Frame = request.Frame
	report.Message = report.Tracking.Message
	report.Accepted = len(cloud.Surfaces)
	report.Rejected = len(cloud.Rejected)
	selected := report.Tracking.Selected
	if passive != nil && passive.review && len(request.Alternatives) == 0 && selected < 0 && report.Tracking.Ambiguous {
		passive.choices = r.roomPositionReviews(passive, report.Tracking, pose, request.Frame, model.Base.FloorY)
	}
	if selected >= 0 {
		fit := report.Tracking.Fits[selected]
		if guidedLook && fit.WallDirections == 1 {
			report.LookScores = model.WallLookScores(fit, pose.Yaw, []float64{0, lookAngle, -lookAngle})
		}
		c := fit.Pose
		alignment := sitenav.Alignment{Origin: pose.Position, Site: c.Position, Rotation: c.Rotation}
		r.localizations = []siteRobotLocalization{{alignment: alignment, pose: pose, frame: request.Frame, floorY: model.Base.FloorY, rms: c.RMS, coverage: c.Coverage, created: time.Now(), surfaceBased: true}}
		r.localizationSequence = sequence
		p := alignment.ToSite(r.observed.Pose.Position)
		report.Candidates = []SiteRobotCandidate{{p.X, -p.Y, r.observed.Pose.Yaw + c.Rotation, model.Base.FloorY, c.RMS, c.Coverage}}
		report.PoseCapturedUnixNanos = r.observed.Pose.Captured.UnixNano()
		report.DeclaredUnixNanos = time.Now().UnixNano()
		referenceCloud := cloud
		referenceCloud.Surfaces = append([]sitenav.Surface(nil), cloud.Surfaces...)
		classes := report.Tracking.Fits[selected].Classes
		for i := range referenceCloud.Surfaces {
			referenceCloud.Surfaces[i].Stable = i < len(classes) && classes[i] == 1
		}
		report.Reference = sitenav.SiteReference(referenceCloud, pose, c, model.Base.FloorY)
	}
	// The overlay is explicitly a provisional fit until the preview is confirmed.
	// A failed match still exposes the best hypothesis without rendering a robot.
	overlayIndex := selected
	if overlayIndex < 0 && len(report.Tracking.Fits) > 0 {
		overlayIndex = 0
	}
	if overlayIndex >= 0 {
		fit := report.Tracking.Fits[overlayIndex]
		a := sitenav.Alignment{Origin: pose.Position, Site: fit.Pose.Position, Rotation: fit.Pose.Rotation}
		for i, v := range cloud.Surfaces {
			p := a.ToSite(sitenav.Point{X: v.Position.X, Y: v.Position.Y})
			class := 0
			if i < len(fit.Classes) {
				class = fit.Classes[i]
			}
			report.Overlay = append(report.Overlay, SiteScanPoint{p.X, model.Base.FloorY + v.Position.Z - cloud.Floor, -p.Y, class})
		}
		for _, v := range cloud.Rejected {
			p := a.ToSite(sitenav.Point{X: v.X, Y: v.Y})
			report.Overlay = append(report.Overlay, SiteScanPoint{p.X, model.Base.FloorY + v.Z - cloud.Floor, -p.Y, 0})
		}
	}
	r.recordLocalizationEvidence(request, input, report, time.Now())
	return report, nil
}

// Preserve cancellation identity while explaining a compute timeout separately
// from transport cancellation or observation readiness failures.
type localizationComputeLimitError struct{}

func (localizationComputeLimitError) Error() string {
	return "Room matching reached its five-second compute limit; no alignment was confirmed."
}
func (localizationComputeLimitError) Unwrap() error { return context.DeadlineExceeded }
func localizationMatchError(request, runtime context.Context, err error) error {
	if errors.Is(err, context.DeadlineExceeded) && request.Err() == nil && runtime.Err() == nil {
		return localizationComputeLimitError{}
	}
	return err
}

// Waiting never exposes an old candidate or allows confirmation. A later fresh
// request must repeat matching under the existing command and epoch checks.
func waitingForFusionObservations(err error) SiteFusionReport {
	message := "Waiting for fresh LiDAR and odometry. " + err.Error()
	return SiteFusionReport{WaitingForObservations: true, Message: message,
		Tracking: sitenav.TrackingResult{Selected: -1, Message: message}}
}

// Camera hints use host arrival time and must have an odometry sample from that
// same instant. Compensate intervening motion before evaluating the live scan.
func pairedVisualHint(v *sitenav.VisualHint, history []sitenav.Pose, current sitenav.Pose, now time.Time) *sitenav.VisualHint {
	if v == nil || !finiteFusion(v.At) || v.At < 0 || v.At > float64(now.Unix())+1 ||
		!v.Position.Valid() || !finiteFusion(v.Yaw) || v.Inliers < 12 ||
		!finiteFusion(v.Residual) || v.Residual < 0 || v.Residual > 5 {
		return nil
	}
	captured := time.Unix(0, int64(v.At*1e9))
	if now.Sub(captured) < 0 || now.Sub(captured) >= 3*time.Second {
		return nil
	}
	var paired *sitenav.Pose
	for i := range history {
		p := &history[i]
		if math.Abs(p.Received.Sub(captured).Seconds()) < .15 &&
			(paired == nil || math.Abs(p.Received.Sub(captured).Seconds()) < math.Abs(paired.Received.Sub(captured).Seconds())) {
			paired = p
		}
	}
	if paired == nil {
		return nil
	}
	copy := *v
	s, c := math.Sincos(v.Yaw - paired.Yaw)
	dx, dy := current.Position.X-paired.Position.X, current.Position.Y-paired.Position.Y
	copy.Position.X += c*dx - s*dy
	copy.Position.Y += s*dx + c*dy
	copy.Yaw += math.Remainder(current.Yaw-paired.Yaw, 2*math.Pi)
	return &copy
}

func finiteFusion(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
func (r *SiteRobot) FuseLocalizationJSON(sequence uint64, data []byte) ([]byte, error) {
	if len(data) > 12<<20 {
		return nil, errors.New("Localization request is too large.")
	}
	var input SiteFusionRequest
	if err := json.Unmarshal(data, &input); err != nil {
		return nil, err
	}
	report, err := r.FuseLocalization(sequence, input)
	if err != nil {
		return nil, err
	}
	return json.Marshal(report)
}

// ValidateSearchGeometry rejects unusable maps before any autonomous turn.
func ValidateSearchGeometry(request SiteFusionRequest) error {
	_, err := request.layeredRoom(nil)
	return err
}
