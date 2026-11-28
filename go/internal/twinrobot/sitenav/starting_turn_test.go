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
