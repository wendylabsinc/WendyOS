package sitenav

import "math"

// TranslationDeparture preserves the clearance to raised returns already in
// the starting margin of a fixed-heading translation. Each separating plane
// is anchored in odometry and survives live replans for this leg only.
type TranslationDeparture struct {
	planes map[obstacleVoxel]departurePlane
}

type departurePlane struct {
	normal Point   // unit normal pointing from the chassis toward the return
	limit  float64 // furthest permitted chassis projection on normal
	height float64
}

func chassisRadius(axis Point, s, c float64) float64 {
	return (HalfLength+Clearance)*math.Abs(axis.X*c+axis.Y*s) +
		(HalfWidth+Clearance)*math.Abs(-axis.X*s+axis.Y*c)
}

func (g Grid) TranslationDeparture(p Pose, margin float64) *TranslationDeparture {
	d := &TranslationDeparture{planes: make(map[obstacleVoxel]departurePlane)}
	s, c := math.Sincos(p.Yaw)
	axes := [...]Point{{1, 0}, {0, 1}, {c, s}, {-s, c}}
	g.sweptCells(p.Position, p.Position, p.Yaw, margin, func(k Cell) bool {
		for _, v := range g.voxels[k] {
			if _, ok := d.planes[v]; ok || g.returnHeights[v] <= 0 {
				continue
			}
			var plane departurePlane
			var best float64
			for _, axis := range axes {
				delta := (v.position.X-p.Position.X)*axis.X + (v.position.Y-p.Position.Y)*axis.Y
				radius := chassisRadius(axis, s, c)
				gap := math.Abs(delta) - radius - v.halfSize*(math.Abs(axis.X)+math.Abs(axis.Y))
				if gap >= margin*(math.Abs(axis.X*c+axis.Y*s)+math.Abs(-axis.X*s+axis.Y*c)) {
					best = 0 // outside the starting margin
					break
				}
				if gap > best {
					sign := math.Copysign(1, delta)
					normal := Point{axis.X * sign, axis.Y * sign}
					// Allow at most 2 mm of odometry jitter across scans, always
					// retaining at least three quarters of the measured separation.
					limit := p.Position.X*normal.X + p.Position.Y*normal.Y + radius + math.Min(.002, gap/4)
					plane = departurePlane{normal, limit, g.returnHeights[v]}
					best = gap
				}
			}
			// Contact, full-cell hazards (including drops), and new returns
			// always use the normal collision check.
			if best > 1e-9 {
				d.planes[v] = plane
			}
		}
		return true
	})
	return d
}

func (d *TranslationDeparture) maintainsGap(v obstacleVoxel, height float64, a, b Point, s, c float64) bool {
	if d == nil {
		return false
	}
	plane, ok := d.planes[v]
	if !ok || height <= 0 || height > plane.height {
		return false
	}
	n := plane.normal
	// At constant yaw the largest projection of the swept chassis occurs
	// at one of the endpoints, including the braking endpoint.
	return math.Max(a.X*n.X+a.Y*n.Y, b.X*n.X+b.Y*n.Y)+chassisRadius(n, s, c) <= plane.limit+1e-9
}
