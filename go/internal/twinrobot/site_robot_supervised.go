package twinrobot

import (
	"errors"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// A supervised floor click may use evidence from advancing scans when the
// Air rounds its clock. Each short leg requires its own observations.
// A fresh click is required after Stop, loss of timing, or a blocked path.
const (
	// MaxSupervisedLegMeters bounds both the planned path and odometry during the move.
	MaxSupervisedLegMeters = 2.0
	maxSupervisedTime      = 8 * time.Second
)

type arrivalLeg struct {
	last      sitenav.Point
	travelled float64
}

func (r *SiteRobot) roundedScan() bool {
	return r.observed.UsingArrivalTime || r.observed.TimingUnavailable
}

func (r *SiteRobot) checkArrivalLeg(now time.Time) error {
	if r.arrivalLeg == nil {
		if r.roundedScan() {
			return errors.New("Go2 scan timing changed. Check the route again.")
		}
		return nil
	}
	if r.routeGuard == nil || !r.strictMeasuredFloor || r.goalHeight == nil || r.frame == "" || !r.moving ||
		r.closed || r.ctx.Err() != nil || r.stopUnconfirmed || now.Sub(r.heartbeat) > 600*time.Millisecond {
		return errors.New("Supervised Go2 control expired.")
	}
	if now.Sub(r.started) >= maxSupervisedTime || r.arrivalLeg.travelled >= MaxSupervisedLegMeters {
		return errors.New("The short Go2 route ended. Choose another spot.")
	}
	return r.observed.SupervisedArrivalReady(now)
}

func verifyShortPath(path []sitenav.Point) error {
	length := 0.0
	for i, p := range path {
		if i > 0 {
			length += path[i-1].Distance(p)
		}
		if !p.Valid() || length > MaxSupervisedLegMeters {
			return errors.New("Choose a closer spot. Supervised routes are limited to 2 m.")
		}
	}
	if len(path) < 2 {
		return errors.New("Choose a different spot on the floor.")
	}
	return nil
}
