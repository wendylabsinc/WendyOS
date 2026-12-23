package sitenav

import "math"

const maxLocalizationObstacles = 128

// LocalizationObstacles samples the same measured raised voxels shown on the
// map. Drops and unknown ground heights have no corresponding wall section.
func (g Grid) LocalizationObstacles() []Point {
	if g.HasRamp() {
		return nil
	}
	columns := map[Cell]bool{}
	for v, h := range g.returnHeights {
		if h > .08 && h <= .375 {
			columns[cell(v.position)] = true
		}
	}
	var points []Point
	for k := range columns {
		points = append(points, center(k))
	}
	sortPoints(points)
	if len(points) <= maxLocalizationObstacles {
		return points
	}
	sampled := make([]Point, maxLocalizationObstacles)
	for i := range sampled {
		sampled[i] = points[i*len(points)/maxLocalizationObstacles]
	}
	return sampled
}

// The registration search already identified the centers of clear 3-by-3
// patches. Check the outer ring to find 5-by-5 patches before subsampling.
func clearPatchCenters(free []Point, cells map[Cell]bool, origin Point) []Point {
	var interior []Point
	for _, p := range free {
		k := cell(p)
		clear := true
		for i := -2; i <= 2 && clear; i++ {
			clear = cells[Cell{k.X + i, k.Y - 2}] && cells[Cell{k.X + i, k.Y + 2}] &&
				cells[Cell{k.X - 2, k.Y + i}] && cells[Cell{k.X + 2, k.Y + i}]
		}
		if clear {
			interior = append(interior, Point{p.X - origin.X, p.Y - origin.Y})
		}
	}
	return interior
}

// A few isolated cells near a wall are normal map discretization errors.
// Four consecutive decimetres inside measured clear patches are a conflict.
func (m *RoomMap) crossesClearFloor(c PoseCandidate, interior []Point) bool {
	type segment struct{ wall, along int }
	bins := map[segment]bool{}
	sn, cs := math.Sincos(c.Rotation)
	for _, p := range interior {
		q := Point{c.Position.X + cs*p.X - sn*p.Y, c.Position.Y + sn*p.X + cs*p.Y}
		d, id := m.nearestSurface(q)
		if id < 0 || d >= .075*.075 {
			continue
		}
		dir := m.surfaces[id].direction
		bin := int(math.Floor((q.X*dir.X + q.Y*dir.Y) / CellSize))
		bins[segment{id, bin}] = true
	}
	for k := range bins {
		if bins[segment{k.wall, k.along + 1}] && bins[segment{k.wall, k.along + 2}] && bins[segment{k.wall, k.along + 3}] {
			return true
		}
	}
	return false
}
