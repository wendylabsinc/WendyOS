package twin

import (
	"context"
	"errors"
	"math"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

type roomControlWaypoint struct {
	X       *float64 `json:"x_m"`
	Y       *float64 `json:"y_m"`
	Floor   *float64 `json:"floor_m"`
	Radius  float64  `json:"radius_m,omitempty"`
	Heading *float64 `json:"heading_rad,omitempty"`
}

type roomControlGoal struct {
	request twinrobot.RoomItinerary
}

func (s *Server) floorGoal(q roomControlRequest) (*roomControlGoal, error) {
	stops := q.Waypoints
	if stops == nil {
		stops = []roomControlWaypoint{{X: q.X, Y: q.Y, Floor: q.Floor}}
	} else if q.X != nil || q.Y != nil || q.Floor != nil || len(stops) == 0 || len(stops) > twinrobot.MaxRoomStops {
		return nil, errors.New("Choose up to eight stops on this floor.")
	}
	room, err := s.Store.Frame(q.Frame)
	if err != nil || room.LocalizationGeometry == nil || !strings.EqualFold(room.LocalizationGeometry.Frame, q.Frame) {
		return nil, errors.New("Choose a point on the saved room floor.")
	}
	architecture := room.LocalizationGeometry.Architecture
	var goal roomControlGoal
	goal.request.OnFloor = func(p sitenav.Point, h float64) bool { return roomFloorPoint(architecture, p.X, p.Y, h) }
	for _, stop := range stops {
		if stop.X == nil || stop.Y == nil || stop.Floor == nil || !(math.Hypot(*stop.X, *stop.Y) <= 1500 && math.Abs(*stop.Floor) <= 1000) ||
			!(stop.Radius >= 0 && stop.Radius <= sitenav.MaxDistance) || stop.Heading != nil && !(math.Abs(*stop.Heading) <= math.Pi) {
			return nil, errors.New("Choose a floor point in this room.")
		}
		point := sitenav.Point{X: *stop.X, Y: *stop.Y}
		if !goal.request.OnFloor(point, *stop.Floor) {
			return nil, errors.New("Choose a point on the saved room floor.")
		}
		goal.request.Stops = append(goal.request.Stops, twinrobot.RoomWaypoint{Point: point, Floor: *stop.Floor, Radius: stop.Radius, Heading: stop.Heading})
	}
	return &goal, nil
}

func (g roomControlGoal) matches(other *roomControlGoal) bool {
	if len(g.request.Stops) != len(other.request.Stops) {
		return false
	}
	for i, s := range g.request.Stops {
		t := other.request.Stops[i]
		if s.Point != t.Point || s.Floor != t.Floor || s.Radius != t.Radius || (s.Heading == nil) != (t.Heading == nil) || s.Heading != nil && *s.Heading != *t.Heading {
			return false
		}
	}
	return true
}

// Only the native measured-grid planner can supply a path. Never substitute
// a straight line or a client-provided path when a preview is unavailable.
func (g roomControlGoal) preview(ctx context.Context, driver any, frame string, out *roomControlReply) (*twinrobot.RoomPlan, error) {
	p, ok := driver.(interface {
		PreviewRoomRoute(context.Context, string, twinrobot.RoomItinerary) (*twinrobot.RoomPlan, error)
	})
	if !ok {
		return nil, errors.New("Route preview is unavailable on this controller.")
	}
	plan, err := p.PreviewRoomRoute(ctx, frame, g.request)
	if err != nil {
		return nil, err
	}
	if plan == nil || len(plan.Path) < 2 || len(plan.Path) > 256 || len(plan.Stops) == 0 || len(plan.Stops) > len(g.request.Stops) {
		return nil, errors.New("The Go2 could not verify the full route.")
	}
	out.Route = make([]roomRoutePoint, len(plan.Path))
	for i, p := range plan.Path {
		if !p.Valid() {
			return nil, errors.New("Invalid Go2 route.")
		}
		out.Route[i] = roomRoutePoint{X: p.X, Y: p.Y}
	}
	for i, stop := range plan.Stops {
		target := g.request.Stops[i]
		if !stop.Point.Valid() || target.Point.Distance(stop.Point) > target.Radius+.0001 || !g.request.OnFloor(stop.Point, target.Floor) {
			return nil, errors.New("The planned stop is outside the chosen floor area.")
		}
		out.Stops = append(out.Stops, roomRoutePoint{X: stop.Point.X, Y: stop.Point.Y})
	}
	return plan, ctx.Err()
}

// Keep a short-lived grant stable across ordinary odometry noise. A different
// preview requires a different grant, including a change to the covered stops.
func (c *roomControlOwner) recordPlan(plan *twinrobot.RoomPlan) {
	if plan == nil {
		return
	}
	previous := c.plan
	c.plan = plan
	if previous == nil || len(previous.Stops) != len(plan.Stops) || len(previous.Path) != len(plan.Path) {
		c.token = ""
		return
	}
	for i, stop := range previous.Stops {
		if stop.Point.Distance(plan.Stops[i].Point) > .001 {
			c.token = ""
			return
		}
	}
	for i, p := range previous.Path {
		if p.Distance(plan.Path[i]) > .12 {
			c.token = ""
			return
		}
	}
}
