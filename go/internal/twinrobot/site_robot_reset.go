package twinrobot

import (
	"errors"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// ResetLocalization explicitly discards a rejected position. Even a stationary
// robot must acknowledge STOP before its navigation frame can be forgotten.
func (r *SiteRobot) ResetLocalization(sequence uint64, frame string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sequence <= r.commandSequence || r.closed || r.ctx.Err() != nil {
		return errors.New("This localization reset is no longer active.")
	}
	if frame == "" || len(frame) > 200 || r.frame != "" && !strings.EqualFold(r.frame, frame) {
		return errors.New("The robot's room frame changed.")
	}
	r.commandSequence = sequence
	if err := r.stopLocked(); err != nil {
		return err
	}
	r.clearMotionFailureLocked()
	r.clearRoomLocalizationLocked()
	r.message = "Position cleared. Find Go2 again."
	return nil
}

// RetireRoomFrame invalidates only this exact alignment. The archive keeps
// the coordinates, but no current motion or new preview can use them.
func (r *SiteRobot) RetireRoomFrame(frame string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if frame == "" || !strings.EqualFold(r.frame, frame) {
		return
	}
	r.intentGeneration++
	r.intentActive = false
	r.motionRecoveryAllowed = false
	if r.commandSequence != ^uint64(0) {
		r.commandSequence++
	}
	r.message = "Room rescanned. Localize Go2 in the new frame."
	if r.moving || r.lookTurn != nil || r.discoveryMove != nil || r.stopUnconfirmed {
		// A failed STOP remains latched and blocks further motion. The retired
		// coordinate system still has to disappear from every subsequent read.
		_ = r.stopLocked()
	}
	r.preview = nil
	r.clearRoomLocalizationLocked()
}

func (r *SiteRobot) clearRoomLocalizationLocked() {
	r.observed.ResetRoomFloor()
	r.alignment = sitenav.Alignment{}
	r.frame = ""
	r.floorY = 0
	r.alignedFloor = nil
	r.localizations = nil
	r.localizationSequence = 0
	r.roomTracking = nil
	r.fusionTracker = sitenav.PoseTracker{}
	r.fusionFrame = ""
	r.fusionEpoch = 0
	r.discoveryHistory = discoveryHistory{}
	r.approachTrail = approachTrail{}
	r.discoveryState, r.lookState, r.lookDirection = 0, 0, 0
	r.goal, r.routeOrigin = sitenav.Point{}, sitenav.Point{}
	r.lastRouteRequest = nil
}
