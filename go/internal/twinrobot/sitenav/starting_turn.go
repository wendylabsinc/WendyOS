package sitenav

import (
	"maps"
	"math"
)

// StartingTurnFloor holds only the cells already hidden when Go2 was standing
// at the start of a search. It is used only for rotation about that position.
type StartingTurnFloor struct {
	hidden map[Cell]bool
	height float64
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

func (g Grid) WithStartingTurnFloor(start *StartingTurnFloor) Grid {
	if start == nil || len(g.Floor) == 0 || math.Abs(g.floorHeight-start.height) > .06 {
		return g
	}
	g.Floor = maps.Clone(g.Floor)
	for c := range start.hidden {
		if !g.Obstacles[c] && !g.belowFloor[c] {
			g.Floor[c] = true
		}
	}
	return g
}
