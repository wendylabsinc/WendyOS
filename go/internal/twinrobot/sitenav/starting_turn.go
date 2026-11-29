package sitenav

import (
	"maps"
	"math"
)

// StanceFloor records a fixed floor allowance in odometry coordinates.
type StanceFloor struct {
	hidden map[Cell]bool
	height float64
	// At a reached viewpoint, remember the raw holes as well as the subset
	// beside a planted foot. A new gap in their measured collar revokes them.
	pocket map[Cell]bool
}

func (g Grid) PlantedStance(d *Departure) bool {
	if d == nil || d.footCount != len(d.feet) {
		return false
	}
	_, count, level := g.supportedFeet(d)
	return level && count == len(d.feet)
}

// SearchStartFloor fixes the supervised starting area to the first measured
// pose. Include only whole grid cells within one metre of the body center.
func (g Grid) SearchStartFloor(p Pose) *StanceFloor {
	if !p.Position.Valid() || !finite(p.Yaw) || len(g.Floor) == 0 {
		return nil
	}
	const radius = 1.0
	start := &StanceFloor{hidden: make(map[Cell]bool), height: g.floorHeight}
	low := cell(Point{p.Position.X - radius, p.Position.Y - radius})
	high := cell(Point{p.Position.X + radius, p.Position.Y + radius})
	for x := low.X; x <= high.X; x++ {
		for y := low.Y; y <= high.Y; y++ {
			c := Cell{x, y}
			mid := center(c)
			dx := math.Abs(mid.X-p.Position.X) + CellSize/2
			dy := math.Abs(mid.Y-p.Position.Y) + CellSize/2
			if dx*dx+dy*dy <= radius*radius && !g.Floor[c] && !g.Obstacles[c] {
				start.hidden[c] = true
			}
		}
	}
	return start
}

// ViewpointTurnFloor covers only cells beside a planted sole in a small
// hole completely surrounded by measured floor. The reported Go2 shadow
// occupied four connected 10 cm cells. A larger or open hole stays unknown.
func (g Grid) ViewpointTurnFloor(d *Departure) *StanceFloor {
	if !g.PlantedStance(d) {
		return nil
	}
	start := &StanceFloor{height: g.floorHeight, hidden: make(map[Cell]bool), pocket: make(map[Cell]bool)}
	g.turnCells(d.Position, d.Yaw, d.Yaw+math.Pi, func(c Cell) bool {
		if g.Floor[c] || start.hidden[c] {
			return true
		}
		for _, foot := range d.feet {
			if distanceToFootCell(foot, c) <= CellSize+go2SoleRadius {
				if pocket := g.enclosedTurnPocket(c, nil); pocket != nil {
					start.hidden[c] = true
					maps.Copy(start.pocket, pocket)
				}
				break
			}
		}
		return true
	})
	return start
}

// Follow diagonal openings as well as edge neighbors. Check the current
// scan, including lower-only returns that are still classified as unknown.
func (g Grid) enclosedTurnPocket(start Cell, frozen map[Cell]bool) map[Cell]bool {
	const maxCells = 4
	pocket := map[Cell]bool{start: true}
	queue := []Cell{start}
	for i := 0; i < len(queue); i++ {
		c := queue[i]
		for y := c.Y - 1; y <= c.Y+1; y++ {
			for x := c.X - 1; x <= c.X+1; x++ {
				n := Cell{x, y}
				if g.Obstacles[n] || g.belowFloor[n] {
					return nil
				}
				if !g.Floor[n] && !pocket[n] {
					if len(pocket) == maxCells || frozen != nil && !frozen[n] {
						return nil
					}
					pocket[n] = true
					queue = append(queue, n)
				}
			}
		}
	}
	return pocket
}

func (g Grid) WithStanceFloor(start *StanceFloor) Grid {
	floor := maps.Clone(g.Floor)
	g.applyStanceFloor(floor, start)
	g.Floor = floor
	return g
}

func (g Grid) applyStanceFloor(floor map[Cell]bool, start *StanceFloor) {
	if g.terrain != nil || start == nil || len(g.Floor) == 0 || math.Abs(g.floorHeight-start.height) > .06 {
		return
	}
	for c := range start.hidden {
		if g.Floor[c] || g.Obstacles[c] {
			continue
		}
		// A lower-only return is still unknown unless the grid identified a
		// drop. Away from the supervised start it also invalidates a foot pocket.
		if start.pocket != nil && (g.belowFloor[c] || g.enclosedTurnPocket(c, start.pocket) == nil) {
			continue
		}
		floor[c] = true
	}
}
