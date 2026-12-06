package sitenav

import (
	"math"
	"testing"
	"time"
)

// The hardware lowstate uses this FR/FL/RR/RL order and omits both tick and
// foot position. Values are rounded from a stationary Go2 encoder sample.
var standingGo2Joints = []float64{
	-.032132, .837430, -1.418987, -.070176, .719741, -1.571760,
	.060754, .732210, -1.456616, .010579, .687642, -1.478621,
}

func standingGo2Pose(at time.Time) Pose {
	return Pose{Position: Point{-.005215, .030994}, Height: .311747,
		Roll: -.045309, Pitch: .010673, Yaw: 1.220922, Captured: at, Received: at}
}

func TestGo2FootContactsUseMeasuredJointsAndBaseOrientation(t *testing.T) {
	at := time.Unix(100, 0)
	var contacts footContacts
	loads := []int16{90, 86, 86, 94}
	for i := 0; i < 4; i++ {
		pose := standingGo2Pose(at)
		contacts.update(standingGo2Joints, loads, nil, at, pose)
		points := contacts.soles(pose, .025, at)
		if i < 2 && len(points) != 0 {
			t.Fatal("an impact or one frame established a planted foot")
		}
		if i >= 2 {
			want := []Vertex{{.202, .112, -.023}, {-.034, .263, -.026}, {.055, -.203, -.027}, {-.191, -.095, -.029}}
			if len(points) != len(want) {
				t.Fatalf("contact count %d", len(points))
			}
			for leg, p := range points {
				if math.Hypot(p.X-want[leg].X, p.Y-want[leg].Y) > .001 || math.Abs(p.Z-want[leg].Z) > .001 {
					t.Fatalf("leg %d at %+v, expected %+v", leg, p, want[leg])
				}
			}
		}
		at = at.Add(50 * time.Millisecond)
	}
}

func TestGo2FootContactsRequireFreshAndContinuousSupport(t *testing.T) {
	base := time.Unix(100, 0)
	for _, fault := range []string{"one impact", "unloaded", "saturated", "moving joint", "illegal joint", "nonfinite joint", "missing joint", "missing force", "stale", "future", "unsynchronized", "replayed pose", "replayed tick", "rolled back tick", "duplicate receipt", "long gap", "changed pose", "raised floor"} {
		t.Run(fault, func(t *testing.T) {
			var contacts footContacts
			force := []int16{90, 0, 0, 0}
			q := append([]float64(nil), standingGo2Joints...)
			var pose Pose
			var at time.Time
			floor := .025
			for i := 0; i < 4; i++ {
				at = base.Add(time.Duration(i) * 50 * time.Millisecond)
				pose = standingGo2Pose(at)
				tick := uint32(i + 1)
				if i == 3 {
					switch fault {
					case "unloaded":
						force[0] = 5
					case "saturated":
						force[0] = math.MaxInt16
					case "moving joint":
						q[0] += .1
					case "illegal joint":
						q[2] = 0
					case "nonfinite joint":
						q[1] = math.NaN()
					case "missing joint":
						q = q[:3]
					case "missing force":
						force = nil
					case "unsynchronized":
						pose.Captured = at.Add(-150 * time.Millisecond)
					case "replayed tick":
						tick--
					case "rolled back tick":
						tick = 1
					case "duplicate receipt":
						at = at.Add(-50 * time.Millisecond)
					case "long gap":
						at = at.Add(time.Second)
						pose = standingGo2Pose(at)
					}
				}
				if fault == "replayed pose" {
					pose.Captured = base
				}
				if fault != "one impact" || i == 3 {
					contacts.update(q, force, &tick, at, pose)
				}
			}
			switch fault {
			case "stale":
				at = at.Add(time.Second)
			case "future":
				at = at.Add(-time.Second)
			case "changed pose":
				pose.Yaw += .1
			case "raised floor":
				floor += .1
			}
			if points := contacts.soles(pose, floor, at); len(points) != 0 {
				t.Fatalf("accepted contact %+v", points)
			}
		})
	}
}

func TestGo2FootContactsResumeAfterTickWrapOrRestart(t *testing.T) {
	for _, lastTick := range []uint32{math.MaxUint32, 1000} {
		var contacts footContacts
		at := time.Unix(100, 0)
		for i, tick := range []uint32{lastTick - 2, lastTick - 1, lastTick, 0, 1, 2} {
			pose := standingGo2Pose(at)
			contacts.update(standingGo2Joints, []int16{90, 0, 0, 0}, &tick, at, pose)
			want := i == 2 || i == 5
			if confirmed := len(contacts.soles(pose, .025, at)) > 0; confirmed != want {
				t.Fatalf("last tick %d, packet %d: contact %v, want %v", lastTick, i, confirmed, want)
			}
			at = at.Add(50 * time.Millisecond)
		}
	}
}

func TestDepartureRechecksIsolatedContactAgainstEachScan(t *testing.T) {
	grid := floorGrid()
	foot := Vertex{.24, -.23, -.025}
	contact := cell(Point{foot.X, foot.Y})
	delete(grid.Floor, contact)
	grid.floorHeight = -.025
	departure := &Departure{feet: [4]Vertex{foot}, footCount: 1}
	if !grid.WithDeparture(departure).Floor[contact] || grid.Floor[contact] {
		t.Fatal("isolated contact should only be present in the departure grid")
	}

	// This neighbor is on the far side of the foot, outside the forward
	// sweep. Losing it must revoke the allowance for the contact itself.
	outside := Cell{contact.X, contact.Y - 1}
	delete(grid.Floor, outside)
	if grid.WithDeparture(departure).Floor[contact] {
		t.Fatal("contact next to an unobserved edge admitted")
	}
	grid.Floor[outside] = true
	grid.Obstacles[outside] = true
	if grid.WithDeparture(departure).Floor[contact] {
		t.Fatal("contact next to a drop admitted")
	}
	delete(grid.Obstacles, outside)
	grid.floorHeight += .15
	if grid.WithDeparture(departure).Floor[contact] {
		t.Fatal("old contact admitted after floor height changed")
	}
}

func TestDepartureFootFringeUsesMeasuredCombinedBodyTilt(t *testing.T) {
	for _, tc := range []struct {
		roll, pitch float64
		level       bool
	}{{0, 0, true}, {.11, .11, true}, {.13, .13, false}, {-.18, 0, false}} {
		o := Observations{FloorHeight: -.025}
		at := time.Unix(100, 0)
		for i := 0; i < 4; i++ {
			at = at.Add(50 * time.Millisecond)
			o.Pose = standingGo2Pose(at)
			o.Pose.Roll, o.Pose.Pitch = tc.roll, tc.pitch
			o.contacts.update(standingGo2Joints, []int16{90, 86, 86, 94}, nil, at, o.Pose)
		}
		d := o.Departure(at)
		if d.footCount < 3 || d.level != tc.level {
			t.Errorf("roll %.2f, pitch %.2f: %d planted feet, level = %v, want %v", tc.roll, tc.pitch, d.footCount, d.level, tc.level)
		}
	}
}

func levelDepartureStance() *Departure {
	return &Departure{level: true, footCount: 3, feet: [4]Vertex{
		{.23, .10, 0}, {-.23, -.10, 0}, {.23, -.10, 0},
	}}
}

func TestDepartureFootFringeRequiresSupportedStanceAndBoundedDistance(t *testing.T) {
	gap := Cell{2, 2} // Starts at (0.20, 0.20), outside the standing body.
	for _, tc := range []struct {
		name   string
		change func(*Departure, *Grid)
		allow  bool
	}{
		{"three planted feet", nil, true},
		{"one millimetre inside radius", func(d *Departure, _ *Grid) { d.feet[0].Y = .079 }, true},
		{"one millimetre outside radius", func(d *Departure, _ *Grid) { d.feet[0].Y = .077 }, false},
		{"diagonal outside radius", func(d *Departure, _ *Grid) { d.feet[0] = Vertex{.105, .105, 0} }, false},
		{"one planted foot", func(d *Departure, _ *Grid) { d.footCount = 1 }, false},
		{"two planted feet", func(d *Departure, _ *Grid) { d.footCount = 2 }, false},
		{"tilted stance", func(d *Departure, _ *Grid) { d.level = false }, false},
		{"staggered heights", func(d *Departure, _ *Grid) { d.feet[1].Z = .04; d.feet[2].Z = -.04 }, false},
		{"third support lost", func(d *Departure, g *Grid) { g.Obstacles[cell(Point{d.feet[2].X, d.feet[2].Y})] = true }, false},
		{"two isolated candidates at one foot", func(d *Departure, g *Grid) { d.feet[0].X = .15; delete(g.Floor, Cell{0, 2}) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, d := floorGrid(), levelDepartureStance()
			delete(g.Floor, gap)
			if tc.change != nil {
				tc.change(d, &g)
			}
			d.fringe = g.departureFootCells(d, g.departureBody(d))
			if got := g.WithDeparture(d).Floor[gap]; got != tc.allow {
				t.Fatalf("gap allowed = %v, want %v", got, tc.allow)
			}
			if g.Floor[gap] {
				t.Fatal("foot allowance entered the raw scan")
			}
		})
	}
}

func TestDepartureFootFringeCannotReachPastInitialBodyRing(t *testing.T) {
	g, d := floorGrid(), levelDepartureStance()
	d.feet[0].Y = .25
	gap := Cell{2, 3} // Five centimetres from this sole but a full cell away from the body ring.
	delete(g.Floor, gap)
	d.fringe = g.departureFootCells(d, g.departureBody(d))
	if g.WithDeparture(d).Floor[gap] {
		t.Fatal("contact near the perimeter extended past the fixed body ring")
	}
}

func TestDepartureFootFringeRechecksBothSidesOfRawShadow(t *testing.T) {
	gap := Cell{2, 2}
	for _, tc := range []struct {
		name   string
		gaps   []Cell
		hazard *Cell
	}{
		{"adjacent unknown", []Cell{{3, 2}}, nil},
		{"diagonal opening", []Cell{{3, 3}}, nil},
		{"nearby drop", nil, &Cell{2, 3}},
		{"body side obstacle", nil, &Cell{1, 1}},
		{"cliff beneath body", []Cell{{2, 1}, {2, 0}, {2, -1}, {2, -2}, {2, -3}, {2, -4}}, nil},
		{"diagonal cliff beneath body", []Cell{{2, 1}, {1, 0}, {0, -1}, {-1, -2}, {-2, -3}, {-3, -4}}, nil},
		{"obstacle on far side of shadow", []Cell{{2, 1}, {1, 0}, {0, -1}, {-1, -2}}, &Cell{-2, -3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, d := floorGrid(), levelDepartureStance()
			delete(g.Floor, gap)
			d.fringe = g.departureFootCells(d, g.departureBody(d))
			if !g.WithDeparture(d).Floor[gap] {
				t.Fatal("isolated occlusion blocked before scan changed")
			}
			for _, c := range tc.gaps {
				delete(g.Floor, c)
			}
			if tc.hazard != nil {
				g.Obstacles[*tc.hazard] = true
			}
			if g.WithDeparture(d).Floor[gap] {
				t.Fatal("blind cell admitted beside an open ledge or hazard")
			}
		})
	}
}

func TestDepartureFootFringeRejectsUncoveredLowerReturns(t *testing.T) {
	gap := Cell{2, 2}
	var flat []Vertex
	for y := -6; y <= 6; y++ {
		for x := -6; x <= 6; x++ {
			c := Cell{x, y}
			if c != gap {
				p := center(c)
				flat = append(flat, Vertex{p.X, p.Y, 0})
			}
		}
	}
	p := center(gap)
	d := levelDepartureStance()
	blind := navigationGrid(flat, 0)
	d.fringe = blind.departureFootCells(d, blind.departureBody(d))
	if !blind.WithDeparture(d).Floor[gap] {
		t.Fatal("expected a qualifying blind cell before lower returns")
	}
	for _, depth := range []float64{-.075, -.15} {
		points := append(append([]Vertex{}, flat...), Vertex{p.X, p.Y, depth})
		g := navigationGrid(points, 0)
		if g.Obstacles[gap] || g.Floor[gap] {
			t.Fatal("isolated lower return must be classified as unknown")
		}
		if g.WithDeparture(d).Floor[gap] {
			t.Fatalf("lower-only cell admitted at Z = %.3f", depth)
		}
		// A lower-only return inside the raw shadow also invalidates the
		// neighboring extension, even if it falls under the original body.
		underBody := Cell{2, 1}
		var shadow []Vertex
		for _, v := range flat {
			if cell(Point{v.X, v.Y}) == underBody {
				v.Z = depth
			}
			shadow = append(shadow, v)
		}
		if navigationGrid(shadow, 0).WithDeparture(d).Floor[gap] {
			t.Fatal("lower-only returns beneath the original body concealed a possible ledge")
		}
		// A buried voxel is irrelevant if LiDAR also measures level floor
		// in the same cell, regardless of which return arrives first.
		for _, mixed := range [][]Vertex{append(points, Vertex{p.X, p.Y, 0}), append([]Vertex{{p.X, p.Y, 0}}, points...)} {
			m := navigationGrid(mixed, 0)
			if !m.Floor[gap] || m.belowFloor[gap] {
				t.Fatal("buried return masked measured floor")
			}
		}
	}
}

func TestDepartureFootFringeCannotTransferToAnotherCell(t *testing.T) {
	g, d := floorGrid(), levelDepartureStance()
	first, next := Cell{0, 2}, Cell{2, 2}
	d.feet[0].X = .15
	delete(g.Floor, first)
	d.fringe = g.departureFootCells(d, g.departureBody(d))
	if !g.WithDeparture(d).Floor[first] {
		t.Fatal("initial foot allowance missing")
	}
	// One scan later the first hole clears and a similar hole appears
	// equally close to the same frozen foot on its other side.
	g.Floor[first] = true
	delete(g.Floor, next)
	if g.WithDeparture(d).Floor[next] {
		t.Fatal("allowance transferred to a newly unobserved cell")
	}
	fresh := *d
	fresh.fringe = g.departureFootCells(&fresh, g.departureBody(&fresh))
	if !g.WithDeparture(&fresh).Floor[next] {
		t.Fatal("new stationary departure did not assess the new gap")
	}
}

func TestStationarySoleAtCellBoundary(t *testing.T) {
	var contacts footContacts
	at := time.Unix(100, 0)
	pose := standingGo2Pose(at)
	foot, ok := go2Sole(pose, 0, standingGo2Joints[:3])
	if !ok {
		t.Fatal("invalid standing joints")
	}
	base := pose.Position.X - foot.X
	for i := 0; i < 4; i++ {
		at = at.Add(50 * time.Millisecond)
		pose.Captured, pose.Received = at, at
		pose.Position.X = base + .0005*float64(2*(i%2)-1)
		contacts.update(standingGo2Joints, []int16{90, 0, 0, 0}, nil, at, pose)
	}
	if len(contacts.soles(pose, .025, at)) != 1 {
		t.Fatal("one millimetre of pose jitter across a grid line lost a planted foot")
	}
}
