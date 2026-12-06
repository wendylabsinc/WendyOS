package sitenav

import (
	"testing"
	"time"
)

func TestTypedObservationsShareFloorAndExpandedBodyChecks(t *testing.T) {
	now := time.Now()
	o := Observations{Body: BodyEnvelope{HalfLength: .35, HalfWidth: .35, Height: 1.4}}
	pose := Pose{Height: .8, Received: now, Captured: now}
	if err := o.ReceivePose(pose, 1, .5, 1.1, now); err != nil {
		t.Fatal(err)
	}
	var points []Vertex
	for x := -20; x <= 20; x++ {
		for y := -20; y <= 20; y++ {
			points = append(points, Vertex{(float64(x) + .5) * .1, (float64(y) + .5) * .1, 0})
		}
	}
	// This return is above Go2's body and outside its narrow footprint but
	// within the configured G1 standing envelope.
	points = append(points, Vertex{0, .28, 1.25})
	if err := o.ReceiveCloud(points, now, now, now, .05); err != nil {
		t.Fatal(err)
	}
	if err := o.Ready(now); err != nil {
		t.Fatal(err)
	}
	if o.Grid.ClearPose(Point{}, 0) {
		t.Fatal("G1 body ignored a measured obstacle")
	}
	defaultGrid := o.Grid
	defaultGrid.body = BodyEnvelope{}
	if !defaultGrid.ClearPose(Point{}, 0) {
		t.Fatal("test obstacle did not distinguish the larger footprint")
	}
	if err := o.ReceiveCloud(points, now, now.Add(time.Millisecond), now.Add(time.Millisecond), .05); err == nil {
		t.Fatal("replayed cloud renewed freshness")
	}
	if !o.CloudAt.IsZero() {
		t.Fatal("replayed cloud remained navigable")
	}
}

func TestTypedPoseRejectsTiltJumpAndStaleCapture(t *testing.T) {
	for _, scenario := range []string{"tilt", "jump", "stale"} {
		t.Run(scenario, func(t *testing.T) {
			now := time.Now()
			o := Observations{Pose: Pose{Height: .8, Received: now.Add(-100 * time.Millisecond), Captured: now.Add(-100 * time.Millisecond)}}
			p := Pose{Height: .8, Received: now, Captured: now}
			up := 1.0
			switch scenario {
			case "tilt":
				up = .89
			case "jump":
				p.Position.X = 1
			case "stale":
				p.Captured = now.Add(-time.Second)
			}
			if err := o.ReceivePose(p, up, .5, 1.1, now); err == nil {
				t.Fatal("invalid pose accepted")
			}
			if o.Pose.Received.Equal(now) {
				t.Fatal("invalid pose renewed freshness")
			}
		})
	}
}
