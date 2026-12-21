package twin

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

type testTripControl struct {
	*testRoomDriver
	blocked bool
	started *twinrobot.RoomPlan
}

func (d *testTripControl) PreviewRoomRoute(ctx context.Context, frame string, trip twinrobot.RoomItinerary) (*twinrobot.RoomPlan, error) {
	if d.blocked || frame != d.state.Frame {
		return nil, errors.New("obstacle")
	}
	path := []sitenav.Point{{X: 1, Y: 1}}
	for _, stop := range trip.Stops {
		path = append(path, stop.Point)
	}
	return &twinrobot.RoomPlan{Stops: trip.Stops, Path: path}, ctx.Err()
}
func (d *testTripControl) GuardedRoomRoute(_ uint64, frame string, plan *twinrobot.RoomPlan, guard func() error) error {
	if err := guard(); err != nil {
		return err
	}
	d.calls++
	d.started = plan
	d.state.Moving = true
	return nil
}
func (f *testControlFit) PreviewRoomRoute(ctx context.Context, frame string, trip twinrobot.RoomItinerary) (*twinrobot.RoomPlan, error) {
	return (&testTripControl{testRoomDriver: f.driver}).PreviewRoomRoute(ctx, frame, trip)
}
func installPreview(t *testing.T, s *Server, d *testRoomDriver, q roomControlRequest) (*testTripControl, roomControlRequest) {
	t.Helper()
	driver := &testTripControl{testRoomDriver: d}
	session := s.robots[q.Handle]
	session.robot = driver
	x, y, z, h, theta := 1., 1.5, 2., 0., .5
	q.Waypoints = []roomControlWaypoint{{X: &x, Y: &y, Floor: &h, Radius: .2}, {X: &x, Y: &z, Floor: &h, Heading: &theta}}
	goal, err := s.floorGoal(q)
	if err != nil {
		t.Fatal(err)
	}
	session.roomControl.goal = goal
	click := q
	click.Action = "move"
	click.Sequence = 1
	return driver, click
}
func TestGo2FloorPreviewBindsStopsToClick(t *testing.T) {
	for _, fault := range []string{"none", "radius", "heading", "order", "extra", "missing", "height", "blocked", "replay"} {
		t.Run(fault, func(t *testing.T) {
			s, d, q, id := roomControlsFixture(t)
			driver, click := installPreview(t, s, d, q)
			ready := s.useRoomControl(t.Context(), id, q)
			if ready.Status != "ready" || ready.Token == "" || len(ready.Route) != 3 || len(ready.Stops) != 2 || d.calls != 0 {
				t.Fatal(ready)
			}
			click.Token = ready.Token
			switch fault {
			case "radius":
				click.Waypoints[0].Radius = .3
			case "heading":
				v := -.3
				click.Waypoints[1].Heading = &v
			case "order":
				click.Waypoints[0], click.Waypoints[1] = click.Waypoints[1], click.Waypoints[0]
			case "extra":
				click.Waypoints = append(click.Waypoints, click.Waypoints[0])
			case "missing":
				click.Waypoints = nil
			case "height":
				v := .2
				click.Waypoints[0].Floor = &v
			case "blocked":
				driver.blocked = true
				if next := s.useRoomControl(t.Context(), id, q); next.Status != "blocked" || next.Token != "" || len(next.Route) > 0 {
					t.Fatal(next)
				}
			}
			reply := s.useRoomControl(t.Context(), id, click)
			if fault == "none" || fault == "replay" {
				if reply.Status != "moving" || d.calls != 1 || driver.started == nil || len(driver.started.Stops) != 2 {
					t.Fatal(reply)
				}
				if fault == "replay" {
					again := s.useRoomControl(t.Context(), id, q)
					click.Sequence, click.Token = 2, again.Token
					if got := s.useRoomControl(t.Context(), id, click); got.Status != "blocked" || d.calls != 1 {
						t.Fatal("trip sent twice")
					}
				}
				d.state.Moving = false
				d.state.RoomStopsReached = 2
				if got := s.useRoomControl(t.Context(), id, q); got.Completed != 2 || got.Status != "ready" {
					t.Fatal(got)
				}
			} else if reply.Status != "blocked" || d.calls != 0 {
				t.Fatal(reply)
			}
		})
	}
}

func TestGo2FloorPreviewOfCandidateDoesNotConfirmIt(t *testing.T) {
	s, d, q, id, fit := fixtureForFloorReview(t)
	driver, click := installPreview(t, s, d, q)
	for _, key := range []string{"", "unknown"} {
		q.PreviewPosition = key
		if review := s.useRoomControl(t.Context(), id, q); review.Status != "review" || review.Token != "" || len(review.Route) > 0 || len(review.Positions) != 1 {
			t.Fatal(review)
		}
	}
	q.PreviewPosition = "opaque-choice"
	ready := s.useRoomControl(t.Context(), id, q)
	if ready.Status != "review" || ready.Token == "" || len(ready.Route) != 3 || fit.confirmed != 0 || d.calls > 0 || d.state.Aligned {
		t.Fatal(ready)
	}
	click.ConfirmPosition, click.Token = q.PreviewPosition, ready.Token
	if got := s.useRoomControl(t.Context(), id, click); got.Status != "moving" || fit.confirmed != 1 || d.calls != 1 || driver.started == nil {
		t.Fatal(got)
	}
}
func TestGo2FloorPreviewRejectsMalformedGoals(t *testing.T) {
	s, _, q, _ := roomControlsFixture(t)
	x, y, h, theta := 1., 2., 0., math.Inf(1)
	for _, bad := range []roomControlWaypoint{{}, {X: &x, Y: &y}, {X: &x, Y: &y, Floor: &h, Radius: -1}, {X: &x, Y: &y, Floor: &h, Heading: &theta}, {X: &x, Y: &y, Floor: &h, Radius: math.NaN()}} {
		q.Waypoints = []roomControlWaypoint{bad}
		if _, err := s.floorGoal(q); err == nil {
			t.Fatal("accepted malformed stop")
		}
	}
	q.Waypoints = []roomControlWaypoint{}
	if _, err := s.floorGoal(q); err == nil {
		t.Fatal("accepted empty route")
	}
	q.Waypoints = []roomControlWaypoint{{X: &x, Y: &y, Floor: &h}}
	q.X = &x
	if _, err := s.floorGoal(q); err == nil {
		t.Fatal("accepted ambiguous request")
	}
}
