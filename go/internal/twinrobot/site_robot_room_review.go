package twinrobot

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// RoomPositionReview is a stationary LiDAR fit held by this robot. There is
// no constructor from a map pin, camera hint or client-supplied coordinate.
type RoomPositionReview interface {
	Current(context.Context) (SiteRobotCandidate, error)
	Confirm(context.Context, string) error
}

type roomPositionReview struct {
	robot                       *SiteRobot
	match                       siteRobotLocalization
	sequence, generation, epoch uint64
}

func (r *SiteRobot) LocalizeForOperator(ctx context.Context, input SiteFusionRequest) (CommandResult, []RoomPositionReview) {
	passive := &passiveLocalizationRequest{ctx: ctx, review: len(input.Alternatives) == 0}
	result := r.localizeStationary(ctx, input, passive)
	if ctx.Err() != nil || result.State != "rejected" || result.Snapshot.Aligned {
		return result, nil
	}
	return result, passive.choices
}

// Only expose competing, independently valid matches from this exact solve.
// Plausible-only fits and those relying on one surface cannot be approved.
func (r *SiteRobot) roomPositionReviews(p *passiveLocalizationRequest, tracking sitenav.TrackingResult, pose sitenav.Pose, frame string, floor float64) []RoomPositionReview {
	if !tracking.Ambiguous || tracking.Selected >= 0 || r.frame != "" {
		return nil
	}
	var choices []RoomPositionReview
	best := math.Inf(1)
	for _, fit := range tracking.Fits {
		if !fit.Valid || !finiteFusion(fit.Cost) {
			continue
		}
		best = math.Min(best, fit.Cost)
		if !sitenav.CompetingFit(best, fit.Cost) || fit.NeedsCorroboration {
			continue
		}
		c := fit.Pose
		if !finiteFusion(c.Position.X) || !finiteFusion(c.Position.Y) || !finiteFusion(c.Rotation) || !finiteFusion(floor) {
			continue
		}
		a := sitenav.Alignment{Origin: pose.Position, Site: c.Position, Rotation: c.Rotation}
		choices = append(choices, &roomPositionReview{
			robot: r, sequence: p.sequence, generation: p.generation, epoch: p.epoch,
			match: siteRobotLocalization{alignment: a, pose: pose, frame: frame, floorY: floor, rms: c.RMS, coverage: c.Coverage, created: time.Now(), surfaceBased: true},
		})
		if len(choices) == 8 {
			break
		}
	}
	return choices
}

func (v *roomPositionReview) checkLocked(ctx context.Context) error {
	r := v.robot
	if err := r.passiveLocalizationReadyLocked(ctx); err != nil {
		return err
	}
	now := time.Now()
	age := now.Sub(v.match.created)
	if age < 0 || age > 8*time.Second || r.frame != "" || r.commandSequence != v.sequence ||
		r.intentGeneration != v.generation || r.poseEpoch != v.epoch || !v.match.current(r.observed.Pose, now) ||
		r.roomTracking == nil || r.roomTracking.frame != v.match.frame || r.roomTracking.epoch != r.poseEpoch {
		return errors.New("The Go2 position needs a new scan.")
	}
	if err := r.observed.SurfaceReady(now); err != nil {
		return err
	}
	if err := r.observed.Ready(now); err != nil {
		return err
	}
	if r.roundedScan() {
		if err := r.observed.SupervisedArrivalReady(now); err != nil {
			return err
		}
	}
	return r.navigationGridLocked(r.departureLocked(now)).PoseClearanceError(r.observed.Pose.Position, r.observed.Pose.Yaw, "Go2")
}

func (v *roomPositionReview) Current(ctx context.Context) (SiteRobotCandidate, error) {
	r := v.robot
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := v.checkLocked(ctx); err != nil {
		return SiteRobotCandidate{}, err
	}
	c := v.match
	p := c.alignment.ToSite(r.observed.Pose.Position)
	return SiteRobotCandidate{X: p.X, Z: -p.Y, Yaw: r.observed.Pose.Yaw + c.alignment.Rotation, FloorY: c.floorY, RMS: c.rms, Coverage: c.coverage}, nil
}

// Confirm consumes the same native sequence barrier as a unique stationary
// match. A separate guarded route still has to pass every departure check.
func (v *roomPositionReview) Confirm(ctx context.Context, frame string) error {
	r := v.robot
	r.mu.Lock()
	defer r.mu.Unlock()
	if frame != v.match.frame {
		return errors.New("This position belongs to another floor.")
	}
	if err := v.checkLocked(ctx); err != nil {
		return err
	}
	r.localizationSequence = v.sequence
	r.localizations = []siteRobotLocalization{v.match}
	defer func() { r.localizations = nil }()
	return r.confirmLocalizationLocked(v.sequence+1, v.sequence, frame, 0, false)
}
