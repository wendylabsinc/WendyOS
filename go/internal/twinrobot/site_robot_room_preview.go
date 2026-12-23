package twinrobot

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

const MaxRoomStops = 8

// RoomWaypoint uses room X, -Z and an optional heading in that same plane.
// Area selection is resolved only by the measured-floor planner.
type RoomWaypoint struct {
	Point         sitenav.Point
	Floor, Radius float64
	Heading       *float64
}

type RoomItinerary struct {
	Stops   []RoomWaypoint
	OnFloor func(sitenav.Point, float64) bool
}

// RoomPlan is a read-only preview. ends indexes the approved stops in Path.
// A client can name a preview, but cannot supply a path for execution.
type RoomPlan struct {
	Path       []sitenav.Point
	Stops      []RoomWaypoint
	ends       []int
	frame      string
	epoch      uint64
	supervised bool
}

// Plan on an immutable, measured grid, outside the robot lock. Stop and new
// odometry must never wait for the path search. No lease is renewed here.
type roomPreview struct {
	grid           sitenav.Grid
	pose           sitenav.Pose
	alignment      sitenav.Alignment
	floorY, floorZ float64
	frame          string
	epoch          uint64
	supervised     bool
}

func (r *SiteRobot) roomPreviewLocked(frame string, a sitenav.Alignment, floorY float64) (roomPreview, error) {
	now := time.Now()
	if r.closed || r.ctx.Err() != nil || r.moving || r.stopUnconfirmed || r.intentActive || now.Sub(r.heartbeat) > 600*time.Millisecond {
		return roomPreview{}, ErrOperatorLease
	}
	if err := r.observed.Ready(now); err != nil {
		return roomPreview{}, err
	}
	if r.roundedScan() {
		if err := r.observed.SupervisedArrivalReady(now); err != nil {
			return roomPreview{}, err
		}
	}
	return roomPreview{grid: r.observed.Grid, pose: r.observed.Pose, alignment: a, floorY: floorY, floorZ: r.observed.FloorHeight, frame: frame, epoch: r.poseEpoch, supervised: r.roundedScan()}, nil
}

// Prefer the centre, then test points inside concentric rings toward the
// approaching robot. Never extend the circle to make a plan fit.
func (w RoomWaypoint) candidates(start sitenav.Point) []sitenav.Point {
	options := []sitenav.Point{w.Point}
	if w.Radius <= 0 {
		return options
	}
	angle := sitenav.Heading(w.Point, start)
	for _, scale := range []float64{.5, .9} {
		for _, i := range []int{0, 1, -1, 2, -2, 3, -3, 4} {
			theta := angle + float64(i)*math.Pi/4
			options = append(options, sitenav.Point{X: w.Point.X + scale*w.Radius*math.Cos(theta), Y: w.Point.Y + scale*w.Radius*math.Sin(theta)})
		}
	}
	return options
}

func (p roomPreview) leg(ctx context.Context, w RoomWaypoint, floor func(sitenav.Point, float64) bool, remaining float64) ([]sitenav.Point, sitenav.Pose, error) {
	var reason error
	for _, candidate := range w.candidates(p.alignment.ToSite(p.pose.Position)) {
		if err := ctx.Err(); err != nil {
			return nil, p.pose, err
		}
		goal := p.alignment.ToRobot(candidate)
		if !goal.Valid() || !floor(candidate, w.Floor) {
			continue
		}
		if distance := p.pose.Position.Distance(goal); distance > remaining {
			reason = errors.New("Choose a closer spot on the floor.")
			continue
		} else if distance < .1 && w.Heading == nil {
			reason = errors.New("Choose a different spot on the floor.")
			continue
		}
		if p.grid.HasRamp() {
			z, ok := p.grid.MeasuredHeight(goal)
			if !ok || math.Abs(w.Floor-(p.floorY+z-p.floorZ)) >= .08 {
				continue
			}
		} else if math.Abs(w.Floor-p.floorY) >= .15 {
			continue
		}
		path, gaits, err := planRoute(p.grid, p.pose, goal, true, false)
		if err != nil {
			reason = err
			continue
		}
		if len(path) < 2 {
			continue
		}
		length := 0.0
		for i := 1; i < len(path); i++ {
			length += path[i-1].Distance(path[i])
		}
		if length > remaining {
			reason = errors.New("Choose a closer spot on the floor.")
			continue
		}
		yaw := routeArrivalYaw(path, gaits, p.pose.Yaw)
		if err = p.grid.PoseClearanceError(goal, yaw, "the destination"); err != nil {
			reason = err
			continue
		}
		if w.Heading != nil {
			target := math.Remainder(*w.Heading-p.alignment.Rotation, 2*math.Pi)
			if !roomTurnClear(p.grid, goal, yaw, target, p.supervised) {
				reason = errors.New("The Go2 cannot safely face that direction here.")
				continue
			}
			yaw = target
		}
		next := p.pose
		next.Position, next.Yaw = goal, yaw
		return path, next, nil
	}
	if reason == nil {
		reason = errors.New("Choose a clear spot on the current floor.")
	}
	return nil, p.pose, reason
}

func (p roomPreview) plan(ctx context.Context, request RoomItinerary) (*RoomPlan, error) {
	if len(request.Stops) == 0 || len(request.Stops) > MaxRoomStops || request.OnFloor == nil {
		return nil, errors.New("Choose up to eight stops on this floor.")
	}
	plan := &RoomPlan{frame: p.frame, epoch: p.epoch, supervised: p.supervised, Path: []sitenav.Point{p.alignment.ToSite(p.pose.Position)}}
	remaining := sitenav.MaxRouteLength
	if p.supervised {
		remaining = MaxSupervisedLegMeters
	}
	for _, w := range request.Stops {
		if !w.Point.Valid() || !finiteFusion(w.Floor) || !(w.Radius >= 0 && w.Radius <= sitenav.MaxDistance) || w.Heading != nil && !(math.Abs(*w.Heading) <= math.Pi) {
			return nil, errors.New("Invalid Go2 destination.")
		}
		path, next, err := p.leg(ctx, w, request.OnFloor, remaining)
		if err != nil {
			// A later stop may be outside the scan or beyond the supervised limit.
			// Offer only the verified prefix for an explicit, separate approval.
			if len(plan.Stops) == 0 {
				return nil, err
			}
			break
		}
		for i := 1; i < len(path); i++ {
			remaining -= path[i-1].Distance(path[i])
			plan.Path = append(plan.Path, p.alignment.ToSite(path[i]))
		}
		w.Point, w.Radius = plan.Path[len(plan.Path)-1], 0
		plan.Stops = append(plan.Stops, w)
		plan.ends = append(plan.ends, len(plan.Path)-1)
		p.pose = next
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if plan.supervised {
		if err := verifyShortPath(plan.Path); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

// Even a non-moving SurfaceDestination would supersede orders or stop an active walk.
func (r *SiteRobot) PreviewRoomRoute(ctx context.Context, frame string, request RoomItinerary) (*RoomPlan, error) {
	r.mu.Lock()
	if frame == "" || !strings.EqualFold(frame, r.frame) {
		r.mu.Unlock()
		return nil, errors.New("Align Go2 with this site first.")
	}
	p, err := r.roomPreviewLocked(frame, r.alignment, r.roomHeight(r.observed.FloorHeight))
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return p.plan(ctx, request)
}

// The operator may inspect a proposed fit without committing the fit.
func (v *roomPositionReview) PreviewRoomRoute(ctx context.Context, frame string, request RoomItinerary) (*RoomPlan, error) {
	r := v.robot
	r.mu.Lock()
	if frame != v.match.frame {
		r.mu.Unlock()
		return nil, errors.New("This position belongs to another floor.")
	}
	if err := v.checkLocked(ctx); err != nil {
		r.mu.Unlock()
		return nil, err
	}
	p, err := r.roomPreviewLocked(frame, v.match.alignment, v.match.floorY)
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return p.plan(ctx, request)
}
