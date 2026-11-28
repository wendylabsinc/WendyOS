package sitenav

import (
	"maps"
	"math"
)

// StartingTurnFloor holds only the cells already hidden when Go2 was standing
// at the start of a turn. It is used only for rotation about that position.
type StartingTurnFloor struct {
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

func (g Grid) StartingTurnFloor(d *Departure) *StartingTurnFloor {
	if !g.PlantedStance(d) {
		return nil
	}
	start := &StartingTurnFloor{hidden: make(map[Cell]bool), height: g.floorHeight}
	// The rectangular body is symmetric under a half turn. Use the same
	// swept cells and angular sampling as the live collision check.
	g.turnCells(d.Position, d.Yaw, d.Yaw+math.Pi, func(c Cell) bool {
		if !g.Floor[c] && !g.Obstacles[c] && !g.belowFloor[c] {
			start.hidden[c] = true
		}
		return true
	})
	return start
}

// ViewpointTurnFloor covers only cells beside a planted sole in a small
// hole completely surrounded by measured floor. The reported Go2 shadow
// occupied four connected 10 cm cells. A larger or open hole stays unknown.
func (g Grid) ViewpointTurnFloor(d *Departure) *StartingTurnFloor {
	if !g.PlantedStance(d) {
		return nil
	}
	start := &StartingTurnFloor{height: g.floorHeight, hidden: make(map[Cell]bool), pocket: make(map[Cell]bool)}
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

func (g Grid) WithStartingTurnFloor(start *StartingTurnFloor) Grid {
	if start == nil || len(g.Floor) == 0 || math.Abs(g.floorHeight-start.height) > .06 {
		return g
	}
	raw := g
	g.Floor = maps.Clone(g.Floor)
	for c := range start.hidden {
		if !raw.Floor[c] && !raw.Obstacles[c] && !raw.belowFloor[c] && (start.pocket == nil || raw.enclosedTurnPocket(c, start.pocket) != nil) {
			g.Floor[c] = true
		}
	}
	return g
}
