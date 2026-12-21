package twinrobot

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func testItinerary(xs ...float64) RoomItinerary {
	req := RoomItinerary{OnFloor: func(_ sitenav.Point, h float64) bool { return h == 0 }}
	for _, x := range xs {
		req.Stops = append(req.Stops, RoomWaypoint{Point: sitenav.Point{X: x}})
	}
	return req
}

func roomStep(r *SiteRobot, x, yaw float64) {
	now := time.Now()
	r.observed.Pose.Position.X = x
	r.observed.Pose.Yaw = yaw
	r.observed.Pose.Captured, r.observed.Pose.Received, r.observed.CloudAt = now, now, now
	r.stepLocked(now)
}

func TestGo2RoomTripOneApprovalThreeStopsAndFacing(t *testing.T) {
	r, f := readySiteRobot()
	req := testItinerary(.45, .9, 1.3)
	heading := .4
	req.Stops[1].Heading = &heading
	plan, err := r.PreviewRoomRoute(t.Context(), r.frame, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Stops) != 3 || len(plan.Path) < 4 || len(f.commands) != 0 || r.roomTrip != nil || r.commandSequence != 0 || len(r.preview) > 0 {
		t.Fatalf("preview changed the robot or omitted stops: %+v", plan)
	}
	if err := r.GuardedRoomRoute(8, r.frame, plan, t.Context().Err); err != nil {
		t.Fatal(err)
	}
	started := r.started
	if len(f.commands) > 0 || !r.moving || r.goal.X != .45 || len(r.Status().Route) < 4 {
		t.Fatal("order not applied atomically")
	}
	roomStep(r, 0, 0)
	if len(f.commands) != 1 || f.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE {
		t.Fatal("walk did not start", r.message)
	}
	roomStep(r, .45, 0)
	if r.roomStopsReached != 0 || f.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatal("skipped the first stop")
	}
	r.stepLocked(time.Now())
	if len(f.commands) != 2 || r.roomStopsReached != 0 {
		t.Fatal("resumed without new samples")
	}
	roomStep(r, .45, 0)
	if !r.moving || r.roomStopsReached != 1 || r.goal.X != .9 || !r.started.Equal(started) {
		t.Fatalf("second leg: %s", r.message)
	}
	roomStep(r, .9, 0)
	roomStep(r, .9, 0)
	if c := f.commands[len(f.commands)-1]; c.Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE || math.Abs(float64(c.Yaw)-sitenav.TurningSpeed) > .0001 {
		t.Fatal("did not face the selected direction", r.message)
	}
	roomStep(r, .9, .4)
	if f.commands[len(f.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatal("did not stop after turning")
	}
	roomStep(r, .9, .4)
	if !r.moving || r.roomStopsReached != 2 || r.goal.X != 1.3 || r.commandSequence != 8 || !r.started.Equal(started) {
		t.Fatalf("third leg: %s", r.message)
	}
	roomStep(r, 1.3, .4)
	if r.roomStopsReached != 3 || r.roomTrip != nil || r.moving || r.Status().RoomStopsReached != 3 || f.commands[len(f.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatalf("last stop: %s", r.message)
	}
}

func TestGo2RoomTripCannotContinueAfterInterruption(t *testing.T) {
	for _, fault := range []string{"stop", "guard", "sensor", "heartbeat", "movement budget", "obstacle", "pose epoch", "drift", "stop failure", "closed", "disconnect"} {
		t.Run(fault, func(t *testing.T) {
			r, f := readySiteRobot()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			plan, err := r.PreviewRoomRoute(ctx, r.frame, testItinerary(.4, 1.2))
			if err != nil {
				t.Fatal(err)
			}
			if err = r.GuardedRoomRoute(1, r.frame, plan, ctx.Err); err != nil {
				t.Fatal(err)
			}
			if fault == "stop failure" {
				f.stopError = errors.New("no receipt")
			}
			roomStep(r, .4, 0)
			switch fault {
			case "stop":
				r.Stop(2)
			case "guard":
				cancel()
			case "sensor":
				// A rejected duplicate may leave the last accepted pose usable.
				// Lose the measurement itself and tick before any new pose.
				r.observed.Pose.Captured = time.Time{}
				r.stepLocked(time.Now())
			case "heartbeat":
				r.heartbeat = time.Time{}
			case "movement budget":
				r.started = time.Now().Add(-31 * time.Second)
			case "obstacle":
				r.observed.Grid.Obstacles[sitenav.Cell{X: 12, Y: 0}] = true
			case "pose epoch":
				r.poseEpoch++
			case "drift":
				r.observed.Pose.Position.Y = .2
			case "closed":
				r.closed = true
			case "disconnect":
				r.streamDisconnected = true
			}
			if r.moving {
				roomStep(r, .4, 0)
			}
			if r.moving || r.roomTrip != nil {
				t.Fatal("continued after losing clearance", r.message)
			}
			for _, c := range f.commands {
				if c.Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
					t.Fatal("unexpected movement")
				}
			}
		})
	}
}

func TestGo2RoomTripChecksImmediatelyBeforeDispatch(t *testing.T) {
	for _, fault := range []string{"heartbeat", "stop", "permission", "transport", "changed pose", "late sensor"} {
		t.Run(fault, func(t *testing.T) {
			r, wire := readySiteRobot()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			plan, err := r.PreviewRoomRoute(ctx, r.frame, testItinerary(.4, 1.2))
			if err != nil {
				t.Fatal(err)
			}
			if err := r.GuardedRoomRoute(1, r.frame, plan, ctx.Err); err != nil {
				t.Fatal(err)
			}
			switch fault {
			case "heartbeat":
				r.heartbeat = time.Now().Add(-601 * time.Millisecond)
			case "stop":
				r.stopUnconfirmed = true
			case "permission":
				cancel()
			case "transport":
				r.streamDisconnected = true
			case "changed pose":
				r.poseEpoch++
			case "late sensor":
				r.observed.CloudAt = time.Time{}
			}
			if err := r.commandAxes(pb.UnitreeCommand_UNITREE_COMMAND_MOVE, 0, 0, .1); err == nil || len(wire.commands) != 0 {
				t.Fatal("sent a command after the last route check expired")
			}
		})
	}
}

func TestGo2RoomTripAreaAndShortPreview(t *testing.T) {
	r, f := readySiteRobot()
	req := testItinerary(1, 1.7, 2.4)
	req.Stops[0].Radius = .5
	req.OnFloor = func(p sitenav.Point, _ float64) bool { return p.X < .9 || p.X > 1.5 }
	p, err := r.roomPreviewLocked(r.frame, r.alignment, r.floorY)
	if err != nil {
		t.Fatal(err)
	}
	p.supervised = true
	plan, err := p.plan(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Stops) != 2 || plan.Stops[0].Point.X >= .9 || plan.Stops[0].Point.Distance(req.Stops[0].Point) > .5 || plan.Path[len(plan.Path)-1].X != 1.7 {
		t.Fatalf("wrong stop/short-route boundary: %+v", plan)
	}
	if r.GuardedRoomRoute(1, r.frame, plan, t.Context().Err) == nil || len(f.commands) > 0 {
		t.Fatal("accepted a different sensor clock or issued motion")
	}
	req.OnFloor = func(sitenav.Point, float64) bool { return false }
	if _, err := p.plan(t.Context(), req); err == nil {
		t.Fatal("planned outside the floor")
	}
}

func TestGo2RoomPreviewIsReadOnlyAndBoundToRobot(t *testing.T) {
	r, f := readySiteRobot()
	req := testItinerary(.5)
	checkBlocked := func(frame string) {
		t.Helper()
		if _, err := r.PreviewRoomRoute(t.Context(), frame, req); err == nil || len(f.commands) > 0 {
			t.Fatal("read mutated controller or approved a blocked state")
		}
	}
	checkBlocked("other/room")
	r.moving = true
	checkBlocked(r.frame)
	r.moving = false
	r.stopUnconfirmed = true
	checkBlocked(r.frame)
	r.stopUnconfirmed = false
	r.heartbeat = time.Time{}
	checkBlocked(r.frame)
	r.heartbeat = time.Now()
	r.observed.CloudAt = time.Time{}
	checkBlocked(r.frame)
	r.observed.CloudAt = time.Now()
	req.Stops[0].Floor = 2
	checkBlocked(r.frame)
	req.Stops[0].Floor = 0
	bad := math.NaN()
	req.Stops[0].Heading = &bad
	checkBlocked(r.frame)
}
