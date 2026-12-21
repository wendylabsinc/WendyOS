package twinrobot

import (
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// Keep the original order's destination, departure allowance and deadline.
// Replanning never creates a new movement order or refreshes a telemetry lease.
func (r *SiteRobot) replanLocked(grid sitenav.Grid, position sitenav.Point) {
	if r.arrivalLeg != nil || r.roomTrip != nil {
		r.message = "Route blocked. Choose a clear spot and check the route again."
		r.stopLocked()
		return
	}
	if r.capture != nil {
		defer func() {
			r.capture.Event(r.serial, "replan", map[string]any{"sequence": r.commandSequence, "goal": r.goal, "route": r.route, "reason": r.message})
		}()
	}
	if err := r.command(pb.UnitreeCommand_UNITREE_COMMAND_STOP, 0, 0); err != nil {
		r.message = "Could not confirm Stop."
		r.stopLocked()
		return
	}
	mapOrder := r.localRouteOrigin != nil || r.goalHeight != nil
	path, gaits, err := planRoute(grid, r.observed.Pose, r.goal, mapOrder, true)
	if err != nil {
		// A partial scan can temporarily close the last passage. Keep the
		// stopped order for one fresh scan while its normal watchdogs run.
		if mapOrder && r.blockedRouteScan.IsZero() && grid.ClearPose(position, r.observed.Pose.Yaw) &&
			grid.CheckLocalDestination(r.goal, false) == nil {
			r.blockedRouteScan = r.observed.CloudAt
			r.route, r.routeGaits, r.preview = nil, nil, nil
			r.forwardOrigin = nil
			r.message = "Route blocked. Waiting for a new scan to try again."
			return
		}
		r.message = "Route blocked. No alternative route: " + err.Error()
		r.stopLocked()
		return
	}
	arrivalYaw := routeArrivalYaw(path, gaits, r.observed.Pose.Yaw)
	if err := r.navigationGridLocked(nil).PoseClearanceError(r.goal, arrivalYaw, "the destination"); err != nil {
		r.message = "Route blocked. No alternative route: " + err.Error()
		r.stopLocked()
		return
	}
	r.blockedRouteScan = time.Time{}
	r.routeGaits = gaits
	r.route = path[1:]
	r.routeOrigin = position
	r.forwardOrigin = nil
	r.message = "Route changed to avoid a blocked area."
	// Planning can outlast a sensor or UI lease. The next tick must recheck
	// freshness and all stopping checks before sending another MOVE.
}
