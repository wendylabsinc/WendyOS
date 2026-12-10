package sitenav

import (
	"math"
	"slices"
	"testing"
	"time"
)

// The rear-right return and encoders are from andreas-dog's blocked stance.
// Reconstruct the 5 cm voxel relative to the body, with controls at the same
// XY above it and alongside it. All consumers receive the same cleaned cloud.
func TestRearLegReturnInNavigationAndMapping(t *testing.T) {
	at := time.Unix(1795963400, 125000000)
	o := Observations{Pose: Pose{Height: .385, Received: at, Captured: at}, JointsAt: at, Joints: []float64{-.109067, .777723, -1.384076, .002551, .718621, -1.542567, .067567, .719918, -1.433205, .046791, .730757, -1.41398}}
	raw := make([]byte, 12*2048)
	for i := range raw[:2048] {
		raw[i] = 255
	}
	const x, y = 60, 60
	for _, p := range [][3]int{{x, y, 4}, {x, y, 11}, {x, y - 3, 4}} {
		raw[p[2]*2048+p[1]*16+p[0]/8] |= 1 << uint(7-p[0]%8)
	}
	origin := []float64{-3.321, -3.100, 0}
	packet := performanceCloudFrame(t, raw, at, origin)
	read := func(o *Observations) {
		t.Helper()
		if err := o.Receive(CloudTopic, packet, true, at, at); err != nil {
			t.Fatal(err)
		}
		if err := o.Ready(at); err != nil {
			t.Fatal(err)
		}
	}
	poseOnly := o
	poseOnly.Joints = nil
	read(&poseOnly)
	read(&o)
	knee := Vertex{origin[0] + 3, origin[1] + 3, .2}
	above := Vertex{knee.X, knee.Y, .55}
	beside := Vertex{knee.X, origin[1] + float64(y-3)*.05, .2}
	has := func(points []Vertex, p Vertex) bool {
		return slices.ContainsFunc(points, func(q Vertex) bool { return math.Abs(q.X-p.X)+math.Abs(q.Y-p.Y)+math.Abs(q.Z-p.Z) < 1e-6 })
	}
	if !has(poseOnly.LocalNavigationSamples, knee) || has(o.LocalNavigationSamples, knee) || !has(o.LocalNavigationSamples, above) || !has(o.LocalNavigationSamples, beside) {
		t.Fatal("wrong points retained for room mapping")
	}
	if !poseOnly.Grid.Obstacles[cell(Point{knee.X, knee.Y})] || o.Grid.Obstacles[cell(Point{knee.X, knee.Y})] || !o.Grid.Obstacles[cell(Point{beside.X, beside.Y})] {
		t.Fatal("wrong collision footprints")
	}
	if !o.Grid.Floor[cell(Point{knee.X, knee.Y})] {
		t.Fatal("measured floor lost beneath knee")
	}
	o.JointsAt = at.Add(-footPairWindow - time.Millisecond)
	o.CloudCapture = 0
	read(&o)
	if !has(o.LocalNavigationSamples, knee) {
		t.Fatal("stale joints suppressed a return")
	}
}

func TestLegFilterTracksEachArticulatedLimbInOdometry(t *testing.T) {
	now := time.Now()
	p := standingGo2Pose(now)
	o := Observations{Pose: p, Joints: standingGo2Joints, JointsAt: now}
	f := o.scanLegs(now, now, .05)
	if f == nil {
		t.Fatal("missing mask")
	}
	for i := range 4 {
		q := standingGo2Joints[i*3 : i*3+3]
		// Independent forward transform of a point inside the thigh.
		x, z := -.12*math.Sin(q[1]), -.12*math.Cos(q[1])
		m := go2HipMount(i)
		y := math.Copysign(.0955, m.Y)
		y, z = math.Cos(q[0])*y-math.Sin(q[0])*z, math.Sin(q[0])*y+math.Cos(q[0])*z
		x, y = x+m.X, y+m.Y
		y, z = math.Cos(p.Roll)*y-math.Sin(p.Roll)*z, math.Sin(p.Roll)*y+math.Cos(p.Roll)*z
		x, z = math.Cos(p.Pitch)*x+math.Sin(p.Pitch)*z, -math.Sin(p.Pitch)*x+math.Cos(p.Pitch)*z
		v := Vertex{p.Position.X + x*math.Cos(p.Yaw) - y*math.Sin(p.Yaw), p.Position.Y + x*math.Sin(p.Yaw) + y*math.Cos(p.Yaw), p.Height + z}
		if !f.contains(v) {
			t.Fatalf("missed thigh %d", i)
		}
		sole, _ := go2Sole(p, i, q)
		if f.contains(sole) {
			t.Fatal("masked contact plane")
		}
	}
	o.Joints = slices.Clone(o.Joints)
	o.Joints[2] = 0
	if o.scanLegs(now, now, .05) != nil {
		t.Fatal("invalid encoder pose produced a mask")
	}
}
