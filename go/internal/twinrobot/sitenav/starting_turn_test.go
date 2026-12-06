package sitenav

import "testing"

func TestSearchStartFloorAroundGo2(t *testing.T) {
	// Stationary andreas-dog replay: an isolated lower return in the cell
	// beneath the body was classified as unknown, with no obstacle or drop.
	pose := Pose{Position: Point{-.466, -.840}, Yaw: -1.41}
	g := floorGrid()
	under := cell(pose.Position)
	near := cell(Point{pose.Position.X + .65, pose.Position.Y})
	outside := cell(Point{pose.Position.X + 1.2, pose.Position.Y})
	delete(g.Floor, under)
	delete(g.Floor, near)
	delete(g.Floor, outside)
	g.belowFloor = map[Cell]bool{under: true}
	start := g.SearchStartFloor(pose)
	lost := cell(Point{pose.Position.X - .65, pose.Position.Y})
	delete(g.Floor, lost) // newly missing ground stays unknown
	plan := g.WithStanceFloor(start)
	if !plan.Floor[under] || !plan.Floor[near] || plan.Floor[outside] || plan.Floor[lost] || g.Floor[under] || g.Floor[near] {
		t.Fatal("starting area failed to cover the local blind cells or escaped its bounds")
	}
	g.Obstacles[under] = true // confirmed drop or occupied voxel on the next scan
	if plan = g.WithStanceFloor(start); plan.Floor[under] || plan.Turn(pose.Position, pose.Yaw, pose.Yaw+.5) {
		t.Fatal("live hazard hidden by starting area")
	}
	delete(g.Obstacles, under)
	g.floorHeight += .1
	if g.WithStanceFloor(start).Floor[under] {
		t.Fatal("starting area survived a change of floor height")
	}
}

func TestViewpointTurnNeedsAllFourFeet(t *testing.T) {
	for _, fault := range []string{"three feet", "tilted", "unlevel contacts", "lower return at foot", "obstacle at foot"} {
		t.Run(fault, func(t *testing.T) {
			g, d := floorGrid(), levelDepartureStance()
			d.footCount = 4
			d.feet[3] = Vertex{-.23, .10, 0}
			atFoot := cell(Point{d.feet[3].X, d.feet[3].Y})
			switch fault {
			case "three feet":
				d.footCount--
			case "tilted":
				d.level = false
			case "unlevel contacts":
				d.feet[0].Z, d.feet[3].Z = .045, -.045
			case "lower return at foot":
				g.belowFloor = map[Cell]bool{atFoot: true}
			case "obstacle at foot":
				g.Obstacles[atFoot] = true
			}
			if g.ViewpointTurnFloor(d) != nil {
				t.Fatal("accepted unsupported viewpoint turn")
			}
		})
	}
}

// Positions and voxel size from andreas-dog's November 29 localization decision.
func TestSearchDepartureWithUnderBodyReturn(t *testing.T) {
	pose := Pose{Position: Point{.230945, -1.641057}, Yaw: 3.013869}
	center := cell(pose.Position)
	self := Point{.1750000000000001, -1.6749999999999998}
	side := Point{.2250000000000001, -1.9249999999999998}
	g := floorGrid()
	delete(g.Floor, center)
	g.belowFloor = map[Cell]bool{center: true}
	g.voxels = make(map[Cell][]obstacleVoxel)
	g.returnHeights = make(map[obstacleVoxel]float64)
	g.addObstacleVoxel(self, .05, .15)
	o := Observations{Pose: pose, Grid: g}
	d := &Departure{Position: pose.Position, Yaw: pose.Yaw}
	turnClear := func() bool {
		return o.DepartureGrid(d).Turn(pose.Position, pose.Yaw, pose.Yaw+1)
	}
	if turnClear() {
		t.Fatal("return cleared without the search allowance")
	}
	d.SearchStart = g.SearchStartFloor(pose)
	if !turnClear() || !o.Grid.Obstacles[center] || o.Grid.Floor[center] {
		t.Fatal("search should turn over the original return and preserve the measured grid")
	}
	o.Pose.Position.X += .2
	if !o.DepartureGrid(d).Obstacles[center] {
		t.Fatal("masked a return exposed by the robot moving away")
	}
	o.Pose = pose
	o.Grid.addObstacleVoxel(Point{self.X + .035, self.Y}, .05, .15)
	if turnClear() {
		t.Fatal("masked a new return sharing the original cell")
	}
	o.Grid.voxels = make(map[Cell][]obstacleVoxel)
	o.Grid.Obstacles = make(map[Cell]bool)
	o.Grid.addObstacleVoxel(self, .05, .15)
	delete(o.Grid.voxels, center) // A confirmed drop occupies the whole cell.
	if turnClear() {
		t.Fatal("masked a drop beneath the body")
	}
	o.Grid.addObstacleVoxel(self, .05, .15)
	o.Grid.addObstacleVoxel(side, .05, .15)
	d.SearchStart = o.Grid.SearchStartFloor(pose)
	plan := o.DepartureGrid(d)
	if plan.Obstacles[center] || !plan.Floor[center] || !plan.Obstacles[cell(side)] || turnClear() {
		t.Fatal("the separate left-side return must still block the turn")
	}
}
