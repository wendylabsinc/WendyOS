package sitenav

import (
	"math"
	"testing"
	"time"
)

func TestOccludedFloorSupportsSurfacesButNeverNavigation(t *testing.T) {
	now := time.Now()
	var points []Vertex
	for x := -14; x <= 14; x++ {
		for y := -14; y <= 14; y++ {
			if x >= 0 && y < 0 {
				continue
			}
			points = append(points, Vertex{(float64(x) + .5) * .1, (float64(y) + .5) * .1, 0})
		}
	}
	for i := -20; i <= 20; i++ {
		for z := 3; z <= 20; z++ {
			points = append(points, Vertex{2, float64(i) * .1, float64(z) * .1}, Vertex{float64(i) * .1, 2, float64(z) * .1})
		}
	}
	o := Observations{Pose: Pose{Height: .3, Received: now, Captured: now}}
	if err := o.ReceiveCloud(points, now, now, now, .05); err != nil {
		t.Fatal(err)
	}
	if err := o.SurfaceReady(now); err != nil {
		t.Fatalf("matching lost usable surfaces: %v", err)
	}
	if o.Ready(now) == nil || o.FloorFault == "" || len(o.Grid.Floor) != 0 {
		t.Fatal("occluded floor enabled navigation")
	}
	if o.SurfaceReady(now.Add(MaxAge+time.Millisecond)) == nil {
		t.Fatal("matching bypassed freshness")
	}
	// Competing floor heights remain unusable, even for matching.
	for i := range points {
		if points[i].Z == 0 && int(math.Floor(points[i].X/.1))%2 == 0 {
			points[i].Z = .18
		}
	}
	if _, err := measuredFloorHeight(points, Point{}, false); err == nil {
		t.Fatal("ambiguous floor accepted for matching")
	}
}
