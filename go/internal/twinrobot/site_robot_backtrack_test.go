package twinrobot

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// Drive the actual search owner and command watchdog through an aisle. Feed
// accepted odometry through the same packet handler as the gateway.
func TestObjectSearchBacktrackInNarrowAisle(t *testing.T) {
	for _, fault := range []string{"clear", "rear obstacle", "floor disappears", "unconfirmed stop", "odometry reset", "operator stop", "stale scan", "still settling", "no stop", "no trail"} {
		t.Run(fault, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, recorder := readySiteRobot()
				r.underBodyAllowance, r.allowUnobservedFloor = true, true
				for x := 3; x <= 25; x++ {
					r.observed.Grid.Obstacles[sitenav.Cell{X: x, Y: 3}] = true
					r.observed.Grid.Obstacles[sitenav.Cell{X: x, Y: -4}] = true
				}
				x := 0.
				tick := func(speed float64) {
					time.Sleep(100 * time.Millisecond)
					now := time.Now()
					x += speed * .1
					raw := fmt.Sprintf(`{"topic":%q,"data":{"position":[%f,0,0.3],"imu_state":{"quaternion":[1,0,0,0]},"stamp":{"sec":%d,"nanosec":%d}}}`, sitenav.PoseTopic, x, now.Unix(), now.Nanosecond())
					r.receiveObservationLocked(sitenav.PoseTopic, []byte(raw), false, now, now)
					if r.observed.Pose.Captured.IsZero() {
						t.Fatal(r.message)
					}
					r.observed.CloudAt, r.heartbeat = now, now
					if r.moving {
						r.stepLocked(now)
					}
				}
				last := func() *pb.UnitreeCommandRequest { return recorder.commands[len(recorder.commands)-1] }
				loc, err := r.BeginLocalizationSearch(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if err := loc.DiscoveryStep(1); err != nil {
					t.Fatal(err)
				}
				tick(0)
				for i := 0; i < 10 && r.moving; i++ {
					tick(last().Forward)
				}
				if r.discoveryState != 2 {
					t.Fatalf("localization approach: %s", r.message)
				}
				loc.Close()
				search, err := r.BeginLocalizationSearch(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				defer search.Close()
				if err := search.DiscoveryStep(1); err != nil {
					t.Fatal(err)
				}
				tick(0)
				tick(last().Forward)
				tick(last().Forward)
				r.observed.Grid.Obstacles[sitenav.Cell{X: 13, Y: 0}] = true
				tick(last().Forward)
				if r.moving || !r.motionRecoveryAllowed || last().Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
					t.Fatalf("forward move did not stop: %s", r.message)
				}
				pocket := x
				if fault != "still settling" && fault != "no trail" {
					tick(0)
					tick(0)
					tick(0)
				}
				if err := search.Look(2, 0); !errors.Is(err, ErrDiscoveryBlocked) {
					t.Fatalf("expected tight aisle: %v", err)
				}
				rear := sitenav.Cell{X: -4, Y: 0} // beyond the reverse target, within braking clearance
				switch fault {
				case "rear obstacle":
					r.observed.Grid.Obstacles[rear] = true
				case "unconfirmed stop":
					r.stopUnconfirmed = true
				case "odometry reset":
					r.poseEpoch++
				case "operator stop":
					r.Stop(100)
				case "stale scan":
					r.observed.CloudAt = time.Now().Add(-time.Second)
				case "no stop":
					r.lastStopAt = time.Time{}
				case "no trail":
					r.approachTrail = approachTrail{}
				}
				count := len(recorder.commands)
				err = search.ObjectSearchBacktrack(3)
				if fault != "clear" && fault != "floor disappears" {
					if err == nil || r.moving || len(recorder.commands) != count {
						t.Fatalf("unsafe retreat %q: %v", fault, err)
					}
					if fault == "rear obstacle" && !strings.Contains(err.Error(), "obstacle or drop") {
						t.Fatal(err)
					}
					waitForScan := fault == "stale scan" || fault == "still settling"
					if errors.Is(err, ErrObservationUnavailable) != waitForScan {
						t.Fatalf("unexpected retry classification for %q: %v", fault, err)
					}
					if fault == "still settling" {
						tick(0)
						tick(0)
						if err := search.ObjectSearchBacktrack(4); err != nil {
							t.Fatalf("fresh stationary samples did not release the retreat: %v", err)
						}
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				tick(0)
				if last().Forward != backtrackSpeed || last().Yaw != 0 {
					t.Fatalf("expected straight reverse command: %v", last())
				}
				if fault == "floor disappears" {
					delete(r.observed.Grid.Floor, rear)
					tick(last().Forward)
					if r.moving || r.discoveryState != 3 || last().Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP || !strings.Contains(r.message, "floor") {
						t.Fatalf("lost rear evidence: %s", r.message)
					}
					return
				}
				for i := 0; i < 12 && r.moving; i++ {
					if last().Forward != backtrackSpeed || last().Yaw != 0 {
						t.Fatal(last())
					}
					tick(last().Forward)
				}
				if r.moving || r.discoveryState != 2 || last().Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP || pocket-x > .65 || x >= .39 {
					t.Fatalf("retreat failed to retrace both approach legs: x=%.2f %s", x, r.message)
				}
				if err := search.ObjectSearchBacktrack(4); err == nil {
					t.Fatal("repeated retreat")
				}
				if !r.discoveryHistory.blockedApproach.enters(sitenav.Point{X: x}, sitenav.Point{X: pocket}) {
					t.Fatal("pocket was not excluded")
				}
				// Even if the aisle now scans clear, the planner must choose a
				// different heading for the remainder of this search.
				openGrid := r.observed.Grid
				openGrid.Obstacles = nil
				next, err := planDiscoveryView(openGrid, r.observed.Pose, r.discoveryHistory, lookSpeed, nil, nil)
				if err != nil || !next.turning || r.discoveryHistory.blockedApproach.enters(next.origin, next.target) {
					t.Fatalf("next viewpoint returns to blocked approach: %+v %v", next, err)
				}
				if err := search.Look(5, 0); err != nil {
					t.Fatalf("cannot turn at retreat endpoint: %v", err)
				}
				tick(0)
				if last().Forward != 0 || math.Abs(last().Yaw) != searchTurnSpeed {
					t.Fatal(last())
				}
			})
		})
	}
}

func TestBacktrackUsesOnlyContinuousStraightApproach(t *testing.T) {
	now := time.Now()
	p := sitenav.Pose{Captured: now, Yaw: math.Pi / 2}
	trail := approachTrail{}
	for _, q := range []sitenav.Pose{
		{Position: sitenav.Point{X: -.4, Y: -.3}, Captured: now},
		{Position: sitenav.Point{Y: -.3}, Yaw: math.Pi / 2, Captured: now},
		{Position: sitenav.Point{Y: -.15}, Yaw: math.Pi / 2, Captured: now},
		p,
	} {
		trail.record(q)
	}
	if d := trail.straightDistance(p); math.Abs(d-.3) > 1e-9 {
		t.Fatalf("cut across an earlier bend: %.3f", d)
	}
	for _, q := range []sitenav.Pose{
		{Captured: now, Yaw: 0},
		{Captured: now.Add(6 * time.Minute), Yaw: p.Yaw},
		{Captured: now, Position: sitenav.Point{X: .1}, Yaw: p.Yaw},
	} {
		if d := trail.straightDistance(q); d != 0 {
			t.Fatalf("accepted obsolete trail: %.3f", d)
		}
	}
	r, _ := readySiteRobot()
	r.approachTrail = trail
	r.observeApproachLocked(now.Add(-2 * time.Second))
	if len(r.approachTrail.points) != 0 {
		t.Fatal("retained trail across odometry outage")
	}
}
