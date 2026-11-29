package twinrobot

import (
	"bytes"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestLocalMapFromRecordedVoxels(t *testing.T) {
	r, _ := readySiteRobot()
	r.frame = ""
	replayAndreasStartingScan(t, r, time.Now())
	s := r.LocalMapSnapshot()
	m := s.LocalMap
	if s.Aligned || s.Ready || m == nil || !m.Navigable || m.Width == 0 || len(m.Cells)%m.Width != 0 {
		t.Fatal("missing unaligned navigation map", s.Message)
	}
	for _, kind := range []byte{0, 1, 2} {
		if !bytes.Contains(m.Cells, []byte{kind}) {
			t.Fatalf("missing cell class %d", kind)
		}
	}
	for i, kind := range m.Cells {
		p := sitenav.Point{X: m.Origin.X + (float64(i%m.Width)+0.5)*m.Resolution,
			Y: m.Origin.Y + (float64(i/m.Width)+0.5)*m.Resolution}
		if (r.observed.Grid.CheckLocalDestination(p, false) == nil) != (kind == 1) {
			t.Fatalf("map disagrees with navigation at %v", p)
		}
	}
	r.observed.CloudAt = time.Now().Add(-time.Second)
	stale := r.LocalMapSnapshot().LocalMap
	if stale.Navigable || !bytes.Equal(m.Cells, stale.Cells) {
		t.Fatal("stale scan should remain viewable only")
	}
	if r.Status().LocalMap != nil || r.Snapshot().LocalMap != nil {
		t.Fatal("unsolicited raster")
	}
}

func TestLocalMapShowsSelectedViewpointUntilStop(t *testing.T) {
	r, commands := robotAtDiscoveryBend(15)
	search := r.NewDesktopSearchMotion(1)
	if err := search.DiscoveryStep(2, 1); err != nil {
		t.Fatal(err)
	}
	move := r.discoveryMove
	if move.nextView == nil {
		t.Fatal("expected a route through a bend")
	}
	m := r.LocalMapSnapshot().LocalMap
	if !slices.Equal(m.ViewpointRoute, []sitenav.Point{move.target, *move.nextView}) || len(m.Route) != 0 || len(commands.commands) != 0 {
		t.Fatal("expected the selected bend and viewpoint before the first movement command", m.ViewpointRoute)
	}
	r.Stop(3)
	if got := r.LocalMapSnapshot().LocalMap.ViewpointRoute; len(got) != 0 {
		t.Fatal("stopped search still shows a viewpoint", got)
	}
}

func TestLocalRouteWithoutRoomAlignment(t *testing.T) {
	r, commands := readySiteRobot()
	r.frame = ""
	// A previous room transform and a distant odometry origin must have no
	// bearing on either the destination or the distance limit.
	r.alignment = sitenav.Alignment{Origin: sitenav.Point{X: 42}, Rotation: 1}
	goal := sitenav.Point{X: 1.05, Y: 0.05}
	if err := r.LocalDestination(1, r.poseEpoch, goal, false); err != nil {
		t.Fatal(err)
	}
	s := r.LocalMapSnapshot()
	if s.Aligned || s.Ready || len(s.Route) != 0 || len(s.LocalMap.ViewpointRoute) != 0 || len(commands.commands) != 0 || r.moving || s.LocalMap.Route[len(s.LocalMap.Route)-1] != goal {
		t.Fatal("local preview leaked into the room or moved Go2")
	}
	if err := r.LocalDestination(2, r.poseEpoch, goal, true); err != nil {
		t.Fatal(err)
	}
	r.stepLocked(time.Now())
	if !r.moving || len(commands.commands) != 1 || commands.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE {
		t.Fatal("local route did not issue movement", r.message)
	}
	r.observed.CloudAt = time.Now().Add(-time.Second)
	r.stepLocked(time.Now())
	if r.moving || commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatal("lost scan did not stop Go2")
	}
}

func TestLocalDestinationRejectsInvalidTargets(t *testing.T) {
	for _, fault := range []string{"aligned", "epoch", "lease", "stale scan", "obstacle", "unknown", "superseded"} {
		t.Run(fault, func(t *testing.T) {
			r, commands := readySiteRobot()
			r.frame = ""
			r.allowUnobservedFloor = true
			goal := sitenav.Point{X: 1.05, Y: .05}
			cell := sitenav.Cell{X: 10, Y: 0}
			switch fault {
			case "aligned":
				r.frame = "site/revision"
			case "epoch":
				r.poseEpoch++
			case "lease":
				r.heartbeat = time.Now().Add(-time.Second)
			case "stale scan":
				r.observed.CloudAt = time.Time{}
			case "obstacle":
				r.observed.Grid.Obstacles[cell] = true
			case "unknown":
				r.allowUnobservedFloor = false
				delete(r.observed.Grid.Floor, cell)
			case "superseded":
				r.commandSequence = 3
			}
			if err := r.LocalDestination(2, 0, goal, true); err == nil || r.moving || len(commands.commands) != 0 {
				t.Fatal("accepted an invalid local order")
			}
		})
	}
}

func TestSupervisedLocalMapGaits(t *testing.T) {
	for _, tc := range []struct {
		name string
		gait routeGait
		goal sitenav.Point
	}{
		{"left", routeLeft, sitenav.Point{Y: .8}}, {"right", routeRight, sitenav.Point{Y: -.8}},
		{"back", routeBackward, sitenav.Point{X: -.8}}, {"forward", routeForward, sitenav.Point{X: .8}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, commands := readySiteRobot()
			r.frame = ""
			r.allowUnobservedFloor = true
			// Only the stance is observed. The display and the planning copy
			// must keep separate meanings for the rest of the floor.
			r.observed.Grid.Floor = map[sitenav.Cell]bool{{}: true}
			if err := r.LocalDestination(1, 0, tc.goal, false); err != nil || len(commands.commands) != 0 {
				t.Fatal("preview", err)
			}
			if err := r.LocalDestination(2, 0, tc.goal, true); err != nil {
				t.Fatal(err)
			}
			if r.routeGait != tc.gait {
				t.Fatalf("got gait %v", r.routeGait)
			}
			now := time.Now()
			for i := 0; i < 100 && r.moving; i++ {
				now = now.Add(100 * time.Millisecond)
				r.observed.Pose.Received, r.observed.Pose.Captured, r.observed.CloudAt, r.heartbeat = now, now, now, now
				r.stepLocked(now)
				cmd := commands.commands[len(commands.commands)-1]
				if cmd.Command == pb.UnitreeCommand_UNITREE_COMMAND_MOVE {
					forward, lateral := tc.gait.axes(sitenav.WalkingSpeed)
					if cmd.Forward != forward || cmd.Lateral != lateral || cmd.Yaw != 0 {
						t.Fatalf("wrong motion: %v", cmd)
					}
					r.observed.Pose.Position.X += cmd.Forward * .1
					r.observed.Pose.Position.Y += cmd.Lateral * .1
				}
			}
			if r.message != "Arrived" || r.moving || r.observed.Pose.Position.Distance(tc.goal) >= .08 {
				t.Fatalf("did not arrive: %s", r.message)
			}
			if len(r.observed.Grid.Floor) != 1 {
				t.Fatal("unknown floor was recorded as measured")
			}
		})
	}
}

func TestMapSidestepUsesRobotHeadingAndStopsForNewHazard(t *testing.T) {
	r, commands := readySiteRobot()
	r.observed.Pose.Yaw = math.Pi / 2
	goal := sitenav.Point{X: -.8}
	if err := r.SurfaceDestination(1, r.frame, goal.X, -goal.Y, 0, true); err != nil {
		t.Fatal(err)
	}
	r.stepLocked(time.Now())
	cmd := commands.commands[len(commands.commands)-1]
	if cmd.Forward != 0 || cmd.Yaw != 0 || cmd.Lateral != discoveryLateralSpeed {
		t.Fatalf("expected left step: %v", cmd)
	}
	r.observed.Grid.Obstacles[sitenav.Cell{X: -8, Y: 0}] = true
	r.stepLocked(time.Now())
	if commands.commands[len(commands.commands)-1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		t.Fatal("continued toward newly detected hazard")
	}
}

func TestLocalMapKeepsOpenFloorAcrossPartialScans(t *testing.T) {
	r, commands := readySiteRobot()
	r.frame = ""
	goal := sitenav.Point{X: 1.05, Y: .05}
	stamp := time.Now().Add(-100 * time.Millisecond)
	scan := func(partial, table bool) {
		t.Helper()
		raw := make([]byte, 2048*6)
		for y := 0; y < 80; y++ {
			for x := 0; x < 80; x++ {
				if partial && x >= 55 {
					continue
				}
				raw[y*16+x/8] |= 1 << uint(7-x%8)
			}
		}
		if table {
			raw[2048*4+40*16+60/8] |= 1 << uint(7-60%8)
		}
		stamp = stamp.Add(time.Millisecond)
		r.observed.Pose.Received, r.observed.Pose.Captured = stamp, stamp
		r.receiveObservationLocked(sitenav.CloudTopic, voxelCloudPacket(t, stamp, raw, []float64{-1.975, -1.975, 0}).Data, true, stamp, stamp)
		if err := r.observed.Ready(stamp); err != nil {
			t.Fatal(err)
		}
	}
	atGoal := func() byte {
		m := r.LocalMapSnapshot().LocalMap
		x, y := int(math.Floor((goal.X-m.Origin.X)/m.Resolution)), int(math.Floor((goal.Y-m.Origin.Y)/m.Resolution))
		if x < 0 || y < 0 || x >= m.Width || y >= len(m.Cells)/m.Width {
			return 0
		}
		return m.Cells[y*m.Width+x]
	}
	scan(false, false)
	scan(true, false)
	if r.observed.Grid.CheckLocalDestination(goal, false) == nil || atGoal() != 1 {
		t.Fatal("partial scan should miss the destination while the map remembers its floor")
	}
	if err := r.LocalDestination(1, r.poseEpoch, goal, false); err != nil {
		t.Fatal("route over remembered floor", err)
	}
	scan(false, true)
	scan(true, false)
	if atGoal() != 2 || r.LocalDestination(2, r.poseEpoch, goal, false) == nil {
		t.Fatal("remembered table leg did not block route")
	}
	scan(false, false)
	if atGoal() != 1 || r.LocalDestination(3, r.poseEpoch, goal, false) != nil {
		t.Fatal("newly observed floor did not reopen route")
	}
	scan(true, false)
	if len(commands.commands) != 0 {
		t.Fatal("route previews issued a robot command")
	}
	if err := r.ResetLocalization(4, "site/revision"); err != nil {
		t.Fatal(err)
	}
	if atGoal() != 0 || r.LocalDestination(5, r.poseEpoch, goal, false) == nil {
		t.Fatal("reset retained floor from before the latest packet")
	}
}
