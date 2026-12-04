package sitenav

import (
	"encoding/json"
	"math"
	"testing"
	"time"
)

// Use the actual compressed odometry-frame wire format, with 5 cm voxels.
// Both landings and the ramp are in a single cloud, as on the approach.
func rampCloud(t *testing.T, pose Point, grade float64, fault string) Observations {
	t.Helper()
	now := time.Now()
	raw := make([]byte, 48*2048)
	ground := func(x float64) float64 { return min(2., max(0., x)) * grade }
	for x := 0; x < 120; x++ {
		for y := 0; y < 100; y++ {
			px := -2. + float64(x)*.05 + .025
			py := -2. + float64(y)*.05 + .025
			z := ground(px)
			if .65 < px && px < 1.35 && -.45 < py && py < .45 {
				switch fault {
				case "gap":
					continue
				case "drop":
					z -= .20
				case "box":
					z += .15
				}
			}
			if fault == "low threshold" && px < -1 || fault == "low bump" && -.35 < px && px < -.25 && math.Abs(py) < .15 {
				z += .05
			}
			if fault == "step" && px >= 1 {
				z += .15
			}
			k := int(math.Round((z + 1) / .05))
			raw[k*2048+y*16+x/8] |= 1 << uint(7-x%8)
		}
	}
	o := Observations{Pose: Pose{Position: pose, Height: ground(pose.X) + .30, Received: now, Captured: now}}
	err := o.Receive(CloudTopic, performanceCloudFrame(t, raw, now, []float64{-1.975, -1.975, -1}), true, now, now)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestMeasuredRampAcrossLandings(t *testing.T) {
	for _, grade := range []float64{1. / 12, -1. / 12, .05} {
		for _, x := range []float64{-.5, .5, 1.5, 2.5} {
			o := rampCloud(t, Point{x, .05}, grade, "")
			if o.Grid.terrain == nil || o.Ready(o.CloudReceived) != nil {
				t.Fatalf("grade %.3f x %.2f: no ramp (%s)", grade, x, o.FloorFault)
			}
			for _, span := range [][2]float64{{-.55, 2.55}, {2.55, -.55}} {
				a, b := Point{span[0], .05}, Point{span[1], .05}
				if !o.Grid.Transition(a, Heading(a, b), b) {
					t.Fatalf("grade %.3f x %.2f: blocked %v", grade, x, span)
				}
			}
		}
	}
}

func TestCrossMeasuredFiveCentimetreThreshold(t *testing.T) {
	for _, fault := range []string{"low threshold", "low bump"} {
		for _, grade := range []float64{0, .05} {
			o := rampCloud(t, Point{-.5, .05}, grade, fault)
			if err := o.Ready(o.CloudReceived); err != nil {
				t.Fatal(err)
			}
			a, b := Point{-1.45, .05}, Point{2.5, .05}
			for _, span := range [][2]Point{{a, b}, {b, a}} {
				if !o.Grid.Transition(span[0], Heading(span[0], span[1]), span[1]) {
					t.Fatalf("blocked measured 5 cm %s on grade %.2f: %v", fault, grade, span)
				}
			}
		}
	}
}

func TestMeasuredRampPreservesHazards(t *testing.T) {
	for _, fault := range []string{"gap", "drop", "box", "step"} {
		t.Run(fault, func(t *testing.T) {
			o := rampCloud(t, Point{-.5, .05}, 1./12, fault)
			for _, g := range []Grid{o.Grid, o.Grid.WithUnobservedFloor(o.Pose.Position), o.Grid.WithDeparture(o.Departure(o.CloudReceived))} {
				if g.Transition(Point{-.5, .05}, 0, Point{2.5, .05}) {
					t.Fatal("straight path crossed", fault)
				}
			}
		})
	}
	for _, grade := range []float64{.30, -.30} {
		o := rampCloud(t, Point{-.5, .05}, grade, "")
		if o.Ready(o.CloudReceived) == nil && o.Grid.WithUnobservedFloor(o.Pose.Position).Transition(o.Pose.Position, 0, Point{2.5, .05}) {
			t.Errorf("supervised route entered %.0f%% grade", grade*100)
		}
	}
	o := rampCloud(t, Point{1, .05}, .30, "")
	if o.Ready(o.CloudReceived) == nil && o.Grid.Transition(Point{1, .05}, 0, Point{2.5, .05}) {
		t.Fatal("accepted steep ramp")
	}
}

func TestFreshRampSupportsPoseBelowOdometryOrigin(t *testing.T) {
	o := rampCloud(t, Point{2.05, .05}, -.10, "")
	now := o.CloudReceived.Add(10 * time.Millisecond)
	body, _ := json.Marshal(map[string]any{"topic": PoseTopic, "data": map[string]any{
		"position": []float64{2.05, .05, .09}, "imu_state": map[string]any{"quaternion": []int{1, 0, 0, 0}},
		"stamp": map[string]any{"sec": now.Unix(), "nanosec": now.Nanosecond()},
	}})
	if !o.Grid.HasRamp() {
		t.Fatal("missing descent")
	}
	if err := o.Receive(PoseTopic, body, false, now, now); err != nil {
		t.Fatal("rejected standing pose on measured descent", err)
	}
	o.Pose.Captured = time.Time{}
	o.CloudAt = now.Add(-2 * MaxAge)
	if err := o.Receive(PoseTopic, body, false, now, now); err == nil {
		t.Fatal("stale terrain authorized out-of-range height")
	}
}

func TestConnectedLandingsKeepShortcutAcrossLedgeBlocked(t *testing.T) {
	// A north-south level split is joined by a ramp two metres to the east.
	// Both landings are reachable, but stepping directly across is unsafe.
	var points []Vertex
	for x := -20; x < 60; x++ {
		for y := -20; y < 40; y++ {
			p := center(Cell{x, y})
			gradeY := min(1., max(0., p.Y/2))
			height := .2 * gradeY
			if p.X < 1 {
				if p.Y < 1 {
					height = 0
				} else {
					height = .2
				}
			}
			points = append(points, Vertex{p.X, p.Y, height})
		}
	}
	start := Point{0, -.5}
	terrain, _ := measuredRamp(points, Pose{Position: start, Height: .3}, .05)
	if terrain == nil {
		t.Fatal("missing connected ramp")
	}
	grid := terrainGrid(points, 0, StandingHeight, .05, terrain)
	if !grid.ClearPose(Point{0, 2}, 0) || !grid.Transition(Point{3, 0}, math.Pi/2, Point{3, 2.5}) {
		t.Fatal("upper landing unreachable by ramp")
	}
	if grid.WithUnobservedFloor(start).Transition(start, math.Pi/2, Point{0, 2}) {
		t.Fatal("took shortcut across ledge")
	}
}
