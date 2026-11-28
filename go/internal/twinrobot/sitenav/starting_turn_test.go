package sitenav

import "testing"

func TestStartingTurnUsesOnlyOriginalBlindCells(t *testing.T) {
	g := floorGrid()
	d := levelDepartureStance()
	d.feet[3] = Vertex{-.23, .10, 0}
	d.footCount = 4
	hidden, measured, outside := Cell{1, 2}, Cell{-1, 2}, Cell{6, 0}
	delete(g.Floor, hidden)
	delete(g.Floor, outside)
	start := g.StartingTurnFloor(d)
	delete(g.Floor, measured)
	grid := g.WithStartingTurnFloor(start)
	if !grid.Floor[hidden] || grid.Floor[measured] || grid.Floor[outside] || g.Floor[hidden] {
		t.Fatal("turn allowance moved, expanded, or changed the scan")
	}
	g.belowFloor = map[Cell]bool{hidden: true}
	if g.WithStartingTurnFloor(start).Floor[hidden] {
		t.Fatal("lower return hidden by starting stance")
	}
	delete(g.belowFloor, hidden)
	g.floorHeight += .1
	if g.WithStartingTurnFloor(start).Floor[hidden] {
		t.Fatal("turn allowance survived a change of floor height")
	}
}

func TestStartingTurnNeedsAllFourFeet(t *testing.T) {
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
			if g.StartingTurnFloor(d) != nil {
				t.Fatal("accepted unsupported starting turn")
			}
		})
	}
}
