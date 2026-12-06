package twinrobot

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func objectFixture(t *testing.T) (*SiteRobot, *ObjectView, [4]float64) {
	t.Helper()
	r, _ := readySiteRobot()
	r.observed.Surfaces.Rejected = []sitenav.Vertex{{X: 2, Y: -.1, Z: .4}, {X: 2, Y: 0, Z: .55}, {X: 2, Y: .1, Z: .7}}
	view, err := r.BeginObjectView(time.Now().UnixNano(), 1280, 720)
	if err != nil {
		t.Fatal(err)
	}
	return r, view, [4]float64{.35, .1, .3, .8}
}

func TestObjectProjectionUsesMeasuredDepthAndRejectsBackground(t *testing.T) {
	r, view, box := objectFixture(t)
	target, err := r.LocateObjectView(view, box)
	if err != nil || math.Abs(target.X-2) > .01 || math.Abs(target.ApproachX-1.1) > .01 || target.Support != 3 || !strings.Contains(target.Calibration, "community-estimated") {
		t.Fatalf("%+v %v", target, err)
	}
	if _, _, err := projectedObject(nil, view.pose, box); err == nil {
		t.Fatal("invented range without measurements")
	}
	points := append(append([]sitenav.Vertex(nil), view.samples...), sitenav.Vertex{X: 4, Y: 0, Z: .6})
	if _, _, err := projectedObject(points, view.pose, box); err == nil {
		t.Fatal("accepted two depths")
	}
	points = append(append([]sitenav.Vertex(nil), view.samples...), sitenav.Vertex{X: 2, Y: .45, Z: .5})
	if _, _, err := projectedObject(points, view.pose, box); err == nil {
		t.Fatal("accepted background extending outside object")
	}
	if _, _, err := projectedObject(view.samples, view.pose, [4]float64{math.NaN(), 0, 1, 1}); err == nil {
		t.Fatal("accepted NaN box")
	}
}

func TestObjectViewRejectsChangedEvidence(t *testing.T) {
	for _, kind := range []string{"expired", "command", "generation", "alignment", "pose", "posture", "tilt", "stale", "object", "unknown-floor"} {
		t.Run(kind, func(t *testing.T) {
			r, view, box := objectFixture(t)
			switch kind {
			case "expired":
				view.at = time.Now().Add(-3 * time.Minute)
			case "command":
				r.commandSequence++
			case "generation":
				r.intentGeneration++
			case "alignment":
				r.alignment.Rotation = .1
			case "pose":
				r.observed.Pose.Position.X = .1
			case "posture":
				r.observed.Pose.Height += .05
			case "tilt":
				r.observed.Pose.Pitch = .1
			case "stale":
				r.observed.CloudAt = time.Now().Add(-time.Second)
			case "object":
				r.observed.Surfaces.Rejected = nil
			case "unknown-floor":
				r.observed.Grid.Floor = map[sitenav.Cell]bool{}
				r.allowUnobservedFloor = true
				r.underBodyAllowance = true
			}
			if _, err := r.LocateObjectView(view, box); err == nil {
				t.Fatal("accepted changed evidence")
			}
		})
	}
}

func TestMeasuredObjectSurvivesUnavailableApproach(t *testing.T) {
	for _, fault := range []string{"no route", "unusable floor"} {
		t.Run(fault, func(t *testing.T) {
			r, _, box := objectFixture(t)
			r.observed.Grid.Floor = nil
			if fault == "unusable floor" {
				r.observed.FloorFault = "insufficient floor"
			}
			view, err := r.BeginObjectView(time.Now().UnixNano(), 1280, 720)
			if err != nil {
				t.Fatal(err)
			}
			target, err := r.LocateObjectView(view, box)
			if err == nil || target.X != 2 || target.Z != 0 || target.Frame != r.frame || !target.CapturedAt.Equal(view.at) {
				t.Fatalf("range or route decision lost: %+v %v", target, err)
			}
		})
	}
}

func TestSearchCompletionReturnsOnlyCorroboratedRoomSighting(t *testing.T) {
	for _, mode := range []string{"aligned", "unmapped", "alignment changed", "object moved"} {
		t.Run(mode, func(t *testing.T) {
			r, _, box := objectFixture(t)
			if mode == "unmapped" {
				r.frame = ""
			}
			owner, err := r.BeginLocalizationSearch(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			now := time.Now()
			view, err := owner.SearchCameraView(now.UnixNano(), now.Add(-time.Millisecond))
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "alignment changed":
				r.alignment.Rotation += .2
			case "object moved":
				for i := range r.observed.Surfaces.Rejected {
					r.observed.Surfaces.Rejected[i].X += 1
				}
			}
			target, err := owner.FinishSearchCameraView(view, box)
			if err != nil || r.moving || r.intentActive {
				t.Fatalf("stationary visual match failed: %v", err)
			}
			if mode == "aligned" {
				if target.Frame != r.frame || target.X != 2 || target.Z != 0 || !target.CapturedAt.Equal(now) {
					t.Fatalf("wrong room sighting: %+v", target)
				}
			} else if target.Frame != "" {
				t.Fatalf("saved unsupported object: %+v", target)
			}
		})
	}
}

func TestObjectViewClockModeAndPosePairing(t *testing.T) {
	r, _, _ := objectFixture(t)
	r.observed.ClockOffset = 3 * time.Second
	if _, err := r.BeginObjectView(time.Now().Add(3*time.Second).UnixNano(), 1280, 720); err != nil {
		t.Fatalf("gateway offset conversion: %v", err)
	}
	if _, err := r.BeginObjectView(time.Now().Add(3*time.Second).UnixNano(), 640, 480); err == nil {
		t.Fatal("accepted wrong mode")
	}
	r.observed.ClockOffset = 0
	r.observed.Pose.Received = time.Now().Add(-500 * time.Millisecond)
	if _, err := r.BeginObjectView(time.Now().UnixNano(), 1280, 720); err == nil {
		t.Fatal("accepted unmatched pose")
	}
}

func TestObjectApproachRejectsStaleAtAtomicDispatch(t *testing.T) {
	r, view, box := objectFixture(t)
	r.commandSequence++
	result := r.ExecuteCommand(context.Background(), Command{Action: "approach_object", ObjectView: view, ObjectBox: box})
	if result.State != "rejected" || r.intentActive || r.moving {
		t.Fatalf("%+v", result)
	}
}

func TestObjectApproachCompletesThroughMeasuredController(t *testing.T) {
	for _, frame := range []string{"site/revision", ""} {
		t.Run(map[bool]string{true: "room", false: "local grid"}[frame != ""], func(t *testing.T) {
			r, _, box := objectFixture(t)
			r.frame = frame
			r.alignment.Site = sitenav.Point{X: 4, Y: -3}
			view, err := r.BeginObjectView(time.Now().UnixNano(), 1280, 720)
			if err != nil {
				t.Fatal(err)
			}
			target, err := r.LocateObjectView(view, box)
			if err != nil || target.Frame != frame {
				t.Fatalf("target=%+v err=%v", target, err)
			}
			if frame == "" {
				if target.X != 2 || math.Abs(target.ApproachX-1.1) > .01 {
					t.Fatalf("wrong odometry target: %+v", target)
				}
				if _, ok := r.PlaceInObjectView(view); ok || view.RecordedTarget(box).Frame != "" {
					t.Fatal("local observation produced a room position")
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			result := make(chan CommandResult, 1)
			go func() {
				result <- r.ExecuteCommand(ctx, Command{Action: "approach_object", ObjectView: view, ObjectBox: box})
			}()
			for {
				select {
				case got := <-result:
					if got.State != "completed" || got.Snapshot.Moving {
						t.Fatalf("%+v", got)
					}
					return
				case <-time.After(5 * time.Millisecond):
					r.mu.Lock()
					now := time.Now()
					r.observed.Pose.Received = now
					r.observed.Pose.Captured = now
					r.observed.CloudAt = now
					if r.moving {
						if math.Abs(r.goal.X-1.1) > .01 || math.Abs(r.goal.Y) > .01 || !r.strictMeasuredFloor {
							t.Errorf("unexpected approach route to %+v (strict=%t)", r.goal, r.strictMeasuredFloor)
						}
						r.observed.Pose.Position = r.goal
						r.stepLocked(now)
					}
					r.mu.Unlock()
				}
			}
		})
	}
}

func TestLocalObjectApproachRevalidatesEvidence(t *testing.T) {
	for _, change := range []string{"odometry reset", "room aligned", "floor lost", "stop unconfirmed", "stale LiDAR"} {
		t.Run(change, func(t *testing.T) {
			r, _, box := objectFixture(t)
			r.frame = ""
			view, err := r.BeginObjectView(time.Now().UnixNano(), 1280, 720)
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "odometry reset":
				r.poseEpoch++
			case "room aligned":
				r.frame = "other/revision"
			case "floor lost":
				r.observed.Grid.Floor = nil
				r.allowUnobservedFloor = true
			case "stop unconfirmed":
				r.stopUnconfirmed = true
			case "stale LiDAR":
				r.observed.CloudAt = time.Now().Add(-time.Minute)
			}
			result := r.ExecuteCommand(t.Context(), Command{Action: "approach_object", ObjectView: view, ObjectBox: box})
			if result.State != "rejected" || r.moving {
				t.Fatalf("started approach after %s: %+v", change, result)
			}
		})
	}
}

// This fixture constructs world returns with an independent forward matrix.
// The production projection must invert all three rotations and the mount.
func TestObjectProjectionMeasuredAttitude(t *testing.T) {
	for _, attitude := range [][3]float64{{0, 0, 0}, {.2, -.2, .7}, {-.2, .15, -.8}} {
		pose := sitenav.Pose{Height: .3, Roll: attitude[0], Pitch: attitude[1], Yaw: attitude[2]}
		cr, sr := math.Cos(pose.Roll), math.Sin(pose.Roll)
		cp, sp := math.Cos(pose.Pitch), math.Sin(pose.Pitch)
		cy, sy := math.Cos(pose.Yaw), math.Sin(pose.Yaw)
		var points []sitenav.Vertex
		var want sitenav.Point
		for _, left := range []float64{-.15, 0, .15} {
			x, y, z := 1.5+objectCameraForward, left+objectCameraLeft, .4+objectCameraAboveBase
			p := sitenav.Vertex{
				X: cy*cp*x + (cy*sp*sr-sy*cr)*y + (cy*sp*cr+sy*sr)*z,
				Y: sy*cp*x + (sy*sp*sr+cy*cr)*y + (sy*sp*cr-cy*sr)*z,
				Z: pose.Height - sp*x + cp*sr*y + cp*cr*z,
			}
			points = append(points, p)
			want.X += p.X / 3
			want.Y += p.Y / 3
		}
		// Camera-relative coordinates are independent of body attitude: depth
		// 1.5 m, up 0.4 m, and left +/-0.15 m. This narrow vertical box excludes
		// the incorrect yaw-only projection for these pitched poses.
		box := [4]float64{.35, .16, .3, .10}
		got, support, err := projectedObject(points, pose, box)
		if err != nil || support != 3 || got.Distance(want) > 1e-9 {
			t.Fatalf("attitude %v: point=%+v support=%d error=%v want=%+v", attitude, got, support, err, want)
		}
	}
}

func TestObjectViewStableTiltAndPostureChanges(t *testing.T) {
	r, _, box := objectFixture(t)
	r.observed.Pose.Roll, r.observed.Pose.Pitch = .08, -.08
	view, err := r.BeginObjectView(time.Now().UnixNano(), 1280, 720)
	if err != nil {
		t.Fatalf("stable measured attitude rejected: %v", err)
	}
	if _, err := r.LocateObjectView(view, box); err != nil {
		t.Fatalf("stable tilted ranging failed: %v", err)
	}
	for _, axis := range []string{"roll", "pitch"} {
		original := r.observed.Pose
		if axis == "roll" {
			r.observed.Pose.Roll += .04
		} else {
			r.observed.Pose.Pitch += .04
		}
		if _, err := r.LocateObjectView(view, box); err == nil {
			t.Fatalf("accepted changed %s", axis)
		}
		r.observed.Pose = original
	}
	// A receipt-time pose with different attitude must also be rejected.
	r.poseHistory = []sitenav.Pose{r.observed.Pose}
	r.poseHistory[0].Received = time.Now()
	r.poseHistory[0].Roll += .04
	r.observed.Pose.Received = time.Now().Add(-100 * time.Millisecond)
	if _, err := r.BeginObjectView(r.poseHistory[0].Received.UnixNano(), 1280, 720); err == nil {
		t.Fatal("accepted mismatched historical posture")
	}
}

func TestObjectProjectionRejectsInvalidGeometry(t *testing.T) {
	_, view, box := objectFixture(t)
	for _, invalid := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		pose := view.pose
		pose.Roll = invalid
		if _, _, err := projectedObject(view.samples, pose, box); err == nil {
			t.Fatal("accepted invalid attitude")
		}
		points := []sitenav.Vertex{{X: invalid}, {Y: invalid}, {Z: invalid}}
		if _, _, err := projectedObject(points, view.pose, box); err == nil {
			t.Fatal("invalid returns supplied depth support")
		}
	}
	points := []sitenav.Vertex{{X: 2, Y: 1e200, Z: .4}, {X: 2, Y: 1e200, Z: .5}, {X: 2, Y: 1e200, Z: .6}}
	if _, _, err := projectedObject(points, view.pose, box); err == nil {
		t.Fatal("overflowing projection supplied depth support")
	}
	pose := view.pose
	pose.Pitch = .5
	if _, _, err := projectedObject(view.samples, pose, box); err == nil {
		t.Fatal("accepted pose outside odometry upright envelope")
	}
}

func TestHistoricalMeasurementAfterRobotMoves(t *testing.T) {
	r, view, box := objectFixture(t)
	r.observed.Pose.Position.X += 1
	if _, err := r.LocateObjectView(view, box); err == nil {
		t.Fatal("old exposure authorized motion")
	}
	recorded := view.RecordedTarget(box)
	if recorded.CapturedAt != view.at || recorded.X != 2 || recorded.Z != 0 {
		t.Fatal("lost capture-time measurement", recorded)
	}
	view.samples = append(view.samples, sitenav.Vertex{X: 4, Y: 0, Z: .55})
	if target := view.RecordedTarget(box); !target.CapturedAt.IsZero() {
		t.Fatal("guessed through ambiguous central returns", target)
	}
}
