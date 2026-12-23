package twin

import (
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// A single valid pose can still need independent geometry even when there are
// no competing poses for landmarkLook to distinguish. Prefer one unvisited
// bearing; live Look planning still decides whether that turn is safe.
func (v searchViewpoints) corroborationLook(pose sitenav.Pose, report twinrobot.SiteFusionReport) (int, bool) {
	if report.WaitingForObservations || report.HasUniqueFit() || report.Tracking.Selected >= 0 {
		return 0, false
	}
	needsView := false
	for _, fit := range report.Tracking.Fits {
		if fit.Valid {
			needsView = fit.NeedsCorroboration
			break
		}
	}
	if !needsView {
		return 0, false
	}
	var available []int
	for _, side := range [...]int{1, -1} {
		target := nominalLookTarget(pose, side)
		visited := false
		for _, previous := range v {
			if !sitenav.DistinctViewpoint(previous, target) {
				visited = true
				break
			}
		}
		if !visited {
			available = append(available, side)
		}
	}
	if len(available) == 1 {
		return available[0], true
	}
	// Both bearings are new: let the existing live planner choose a clear side.
	return 0, len(available) == 2
}
