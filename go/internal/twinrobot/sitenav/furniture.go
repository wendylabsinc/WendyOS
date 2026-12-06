package sitenav

import (
	"math"
	"slices"
)

// Index the model's horizontal triangles by half-metre tiles. Very large faces
// are checked directly, bounding the number of index entries per triangle.
type furnitureTops struct {
	tiles     map[Cell][]int
	triangles []Triangle
	large     []int
}

func topTile(x, y float64) Cell { return Cell{int(math.Floor(x * 2)), int(math.Floor(y * 2))} }

func (tops *furnitureTops) add(t Triangle) {
	id := len(tops.triangles)
	tops.triangles = append(tops.triangles, t)
	lo := topTile(min(t[0].X, t[1].X, t[2].X), -max(t[0].Z, t[1].Z, t[2].Z))
	hi := topTile(max(t[0].X, t[1].X, t[2].X), -min(t[0].Z, t[1].Z, t[2].Z))
	if (hi.X-lo.X+1)*(hi.Y-lo.Y+1) > 64 {
		tops.large = append(tops.large, id)
		return
	}
	if tops.tiles == nil {
		tops.tiles = make(map[Cell][]int)
	}
	for y := lo.Y; y <= hi.Y; y++ {
		for x := lo.X; x <= hi.X; x++ {
			k := Cell{x, y}
			tops.tiles[k] = append(tops.tiles[k], id)
		}
	}
}

func (tops *furnitureTops) distance(p Vertex) float64 {
	best := .0625
	for _, ids := range [2][]int{tops.tiles[topTile(p.X, p.Y)], tops.large} {
		for _, id := range ids {
			t := &tops.triangles[id]
			dz := p.Z - (t[0].Y+t[1].Y+t[2].Y)/3
			if math.Abs(dz) > .2 || dz*dz >= best {
				continue
			}
			cross := func(a, b Vertex) float64 { return (b.X-a.X)*(p.Y+a.Z) + (b.Z-a.Z)*(p.X-a.X) }
			u, v, w := cross(t[0], t[1]), cross(t[1], t[2]), cross(t[2], t[0])
			if (u >= 0 && v >= 0 && w >= 0) || (u <= 0 && v <= 0 && w <= 0) {
				best = dz * dz
			}
		}
	}
	return best
}

// Group measured horizontal columns into patches. Repeated samples on one
// table have one vote regardless of its size or the LiDAR point density.
type furniturePatch []Vertex

func furniturePatches(scan []Surface, pose Pose, floorOffset float64) []furniturePatch {
	columns := make(map[Cell]Vertex)
	for _, s := range scan {
		if s.Horizontal {
			k := cell(Point{s.Position.X, s.Position.Y})
			if old, ok := columns[k]; !ok || s.Position.Z > old.Z {
				columns[k] = s.Position
			}
		}
	}
	var patches []furniturePatch
	for _, s := range scan {
		if !s.Horizontal {
			continue
		}
		start := cell(Point{s.Position.X, s.Position.Y})
		v, ok := columns[start]
		if !ok {
			continue
		}
		delete(columns, start)
		patch := []Vertex{v}
		for i := 0; i < len(patch); i++ {
			p := patch[i]
			k := cell(Point{p.X, p.Y})
			for dy := -1; dy <= 1; dy++ {
				for dx := -1; dx <= 1; dx++ {
					next := Cell{k.X + dx, k.Y + dy}
					q, ok := columns[next]
					if !ok || math.Abs(q.Z-p.Z) > .055 {
						continue
					}
					patch = append(patch, q)
					delete(columns, next)
				}
			}
		}
		if len(patch) < 8 {
			continue
		}
		// Test the whole connected footprint, tolerating isolated clutter.
		// A gradual ramp must not become a series of horizontal landmarks.
		heights := make([]float64, len(patch))
		for i, p := range patch {
			heights[i] = p.Z
		}
		slices.Sort(heights)
		median := heights[len(heights)/2]
		level := patch[:0]
		for _, p := range patch {
			if math.Abs(p.Z-median) <= .055 {
				level = append(level, p)
			}
		}
		if len(level) < 8 || len(level)*5 < len(patch)*4 {
			continue
		}
		patch = level
		// Sample the whole connected footprint, bounding the cost per trial pose.
		points := make(furniturePatch, min(16, len(patch)))
		for i := range points {
			q := patch[i*len(patch)/len(points)]
			points[i] = Vertex{q.X - pose.Position.X, q.Y - pose.Position.Y, q.Z + floorOffset}
		}
		patches = append(patches, points)
	}
	return patches
}

func (model *LayeredRoom) patchAgreement(patches []furniturePatch, position Point, cs, sn float64) (first, second float64) {
	if len(model.tops.triangles) == 0 {
		return 0, 0
	}
	for _, patch := range patches {
		var agreement float64
		for _, p := range patch {
			q := Vertex{position.X + cs*p.X - sn*p.Y, position.Y + sn*p.X + cs*p.Y, p.Z}
			d := model.tops.distance(q)
			agreement += math.Max(0, 1-d/(.12*.12))
		}
		agreement /= float64(len(patch))
		if agreement > first {
			first, second = agreement, first
		} else if agreement > second {
			second = agreement
		}
	}
	return first, second
}

func (model *LayeredRoom) constrainsAlongWall(patches []furniturePatch, position, direction Point, cs, sn, agreement float64) bool {
	for _, shift := range [...]float64{-.35, .35} {
		shifted := Point{position.X + shift*direction.X, position.Y + shift*direction.Y}
		first, second := model.patchAgreement(patches, shifted, cs, sn)
		if first+.5*second >= agreement-.25 {
			return false
		}
	}
	return true
}
