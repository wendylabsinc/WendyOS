package sitenav

import "math"

// Corridor retains measured floor in a straight doorway lane, including the
// departure turning area. It cannot remove a measured obstacle or add floor.
type Corridor struct {
	From, To  Point
	HalfWidth float64
}

func (g Grid) WithCorridor(c Corridor) Grid {
	floor := make(map[Cell]bool)
	dx, dy := c.To.X-c.From.X, c.To.Y-c.From.Y
	length := math.Hypot(dx, dy)
	if length < .1 || !c.From.Valid() || !c.To.Valid() || c.HalfWidth <= 0 || math.IsNaN(c.HalfWidth) {
		g.Floor = floor
		return g
	}
	for cell, clear := range g.Floor {
		x, y := (float64(cell.X)+.5)*CellSize-c.From.X, (float64(cell.Y)+.5)*CellSize-c.From.Y
		along, across := (x*dx+y*dy)/length, math.Abs(x*dy-y*dx)/length
		if clear && ((along >= -.6 && along <= length+.6 && across <= c.HalfWidth) || math.Hypot(x, y) <= .65) {
			floor[cell] = true
		}
	}
	g.Floor = floor
	return g
}
