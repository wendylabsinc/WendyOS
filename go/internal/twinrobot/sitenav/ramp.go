package sitenav

import "math"

// Fit one plane per square metre. Fit limits apply to the measured surface;
// they are not specifications for the robot's gait.
const maxRampGrade = .12

// Compare measured ground elevations in metres, allowing for rounding at 5 cm.
const maxFloorBump = .05 + 1e-6

type rampPatch struct {
	blockedX, blockedY bool    // measured discontinuity along the positive edge
	z, dx, dy          float64 // height at patch centre, rise per metre along X and Y
}

type rampSurface map[Cell]rampPatch

func patchCell(p Point) Cell { return Cell{int(math.Floor(p.X)), int(math.Floor(p.Y))} }

func (s rampSurface) height(p Point) (float64, bool) {
	key := patchCell(p)
	patch, ok := s[key]
	return patch.height(key, p), ok
}

func (p rampPatch) height(key Cell, at Point) float64 {
	return p.z + p.dx*(at.X-float64(key.X)-.5) + p.dy*(at.Y-float64(key.Y)-.5)
}

// Each column votes once. Keep vertically mixed columns out of the fit so a
// shelf, overhang or clutter above a ramp cannot become a walking surface.
type patchSamples struct {
	top, bottom [100]float64
	seen        [100]bool
}

func groundQuadrant(x, y float64) int {
	q := 0
	if x >= 0 {
		q++
	}
	if y >= 0 {
		q += 2
	}
	return q
}

func (s *patchSamples) fit() (rampPatch, bool) {
	var n, x, y, z, xx, xy, yy, xz, yz float64
	var quarters [4]int
	hasStep := false
	for i, present := range s.seen {
		if !present {
			continue
		}
		h := s.top[i]
		if h-s.bottom[i] > .06 {
			return rampPatch{}, false
		}
		// A sharp change between adjacent columns is a step even if the
		// least-squares plane averaged over the entire patch looks gentle.
		if i%10 > 0 && s.seen[i-1] && math.Abs(h-s.top[i-1]) > .055 ||
			i >= 10 && s.seen[i-10] && math.Abs(h-s.top[i-10]) > .055 {
			hasStep = true
		}
		a, b := (float64(i%10)-4.5)*CellSize, (float64(i/10)-4.5)*CellSize
		quarters[groundQuadrant(a, b)]++
		n++
		x += a
		y += b
		z += h
		xx += a * a
		xy += a * b
		yy += b * b
		xz += a * h
		yz += b * h
	}
	for _, count := range quarters {
		if count < 12 {
			return rampPatch{}, false
		}
	}
	xx -= x * x / n
	xy -= x * y / n
	yy -= y * y / n
	xz -= x * z / n
	yz -= y * z / n
	det := xx*yy - xy*xy
	if det <= 0 {
		return rampPatch{}, false
	}
	p := rampPatch{dx: (xz*yy - yz*xy) / det, dy: (yz*xx - xz*xy) / det}
	if hasStep && math.Hypot(p.dx, p.dy) <= maxRampGrade {
		return rampPatch{}, false
	}
	p.z = (z - p.dx*x - p.dy*y) / n
	for i, present := range s.seen {
		if !present {
			continue
		}
		predicted := p.z + p.dx*(float64(i%10)-4.5)*CellSize + p.dy*(float64(i/10)-4.5)*CellSize
		if math.Abs(s.top[i]-predicted) > maxFloorBump {
			return rampPatch{}, false
		}
	}
	return p, true
}

// Check both ends of the common edge. Two individually level patches on
// different steps must never be joined into a ramp.
func (s rampSurface) connectedEdge(key, next Cell, samples map[Cell]*patchSamples) bool {
	p, other := s[key], s[next]
	dx, dy := float64(next.X-key.X), float64(next.Y-key.Y)
	for _, end := range []float64{-.5, .5} {
		at := Point{float64(key.X) + .5 + dx*.5 + dy*end, float64(key.Y) + .5 + dy*.5 + dx*end}
		if math.Abs(p.height(key, at)-other.height(next, at)) > maxFloorBump {
			return false
		}
	}
	// A step between individual measured columns can exceed the fitted
	// height difference. Require measured contact along the shared edge.
	contacts := 0
	left, right := samples[key], samples[next]
	for i := 0; i < 10; i++ {
		a, b := 90+i, i
		if key.X != next.X {
			a, b = 10*i+9, 10*i
		}
		if left.seen[a] && right.seen[b] {
			if math.Abs(left.top[a]-right.top[b]) > .055 {
				return false
			}
			contacts++
		}
	}
	return contacts >= 3
}

// The second result retains measured over-grade ground even when no
// walkable ramp connects to the robot (for example, at a downhill lip).
func measuredRamp(points []Vertex, pose Pose, resolution float64) (rampSurface, map[Cell]float64) {
	var steep map[Cell]float64
	// Coarser voxels cannot distinguish a ramp from the existing step limit.
	if resolution > .05+1e-6 {
		return nil, steep
	}
	samples := map[Cell]*patchSamples{}
	for _, v := range points {
		p := Point{v.X, v.Y}
		c := cell(p)
		// Derive both indices from the same 10 cm cell, including for
		// negative coordinates and returns just below a metre boundary.
		k := patchCell(center(c))
		s := samples[k]
		if s == nil {
			s = &patchSamples{}
			samples[k] = s
		}
		i := c.X - k.X*10 + (c.Y-k.Y*10)*10
		if !s.seen[i] {
			s.top[i], s.bottom[i], s.seen[i] = v.Z, v.Z, true
		} else {
			s.top[i] = math.Max(s.top[i], v.Z)
			s.bottom[i] = math.Min(s.bottom[i], v.Z)
		}
	}
	patches := rampSurface{}
	hasIncline := false
	for k, s := range samples {
		if p, ok := s.fit(); ok {
			if math.Hypot(p.dx, p.dy) > maxRampGrade {
				if steep == nil {
					steep = make(map[Cell]float64)
				}
				for i, present := range s.seen {
					if present {
						steep[Cell{k.X*10 + i%10, k.Y*10 + i/10}] = s.top[i]
					}
				}
				continue
			}
			patches[k] = p
			hasIncline = hasIncline || math.Hypot(p.dx, p.dy) >= .035
		}
	}
	if !hasIncline {
		return nil, steep
	}
	start := patchCell(pose.Position)
	floor, ok := patches.height(pose.Position)
	if !ok || pose.Height-floor < .16 || pose.Height-floor > .50 {
		return nil, steep
	}
	// Cache each shared edge once. If the patches also connect by a longer
	// route, the direct crossing must still be blocked in the collision grid.
	for key, p := range patches {
		right, above := Cell{key.X + 1, key.Y}, Cell{key.X, key.Y + 1}
		if _, ok := patches[right]; ok {
			p.blockedX = !patches.connectedEdge(key, right, samples)
		}
		if _, ok := patches[above]; ok {
			p.blockedY = !patches.connectedEdge(key, above, samples)
		}
		patches[key] = p
	}
	connected := rampSurface{start: patches[start]}
	queue := []Cell{start}
	low, high := floor, floor
	inclined := false
	var quadrants [4]int
	for i := 0; i < len(queue); i++ {
		k := queue[i]
		p := patches[k]
		inclined = inclined || math.Hypot(p.dx, p.dy) >= .035
		low, high = math.Min(low, p.z), math.Max(high, p.z)
		for index, present := range samples[k].seen {
			if !present {
				continue
			}
			at := center(Cell{k.X*10 + index%10, k.Y*10 + index/10})
			d := at.Distance(pose.Position)
			if d < .35 || d > 1.5 {
				continue
			}
			quadrants[groundQuadrant(at.X-pose.Position.X, at.Y-pose.Position.Y)]++
		}
		for _, n := range []Cell{{k.X - 1, k.Y}, {k.X + 1, k.Y}, {k.X, k.Y - 1}, {k.X, k.Y + 1}} {
			other, exists := patches[n]
			blocked := n.X > k.X && p.blockedX || n.X < k.X && other.blockedX || n.Y > k.Y && p.blockedY || n.Y < k.Y && other.blockedY
			if _, seen := connected[n]; !seen && exists && !blocked {
				connected[n] = other
				queue = append(queue, n)
			}
		}
	}
	if !inclined || high-low < .08 {
		return nil, steep
	}
	if quadrants[0]+quadrants[1]+quadrants[2]+quadrants[3] < 100 {
		return nil, steep
	}
	for _, n := range quadrants {
		if n < 15 {
			return nil, steep
		}
	}
	return connected, steep
}

// Patches on opposite sides of a ledge may both be reachable via a ramp
// elsewhere. Keep the direct crossing closed along their common edge.
func (s rampSurface) blockLedges(g *Grid) {
	for key, p := range s {
		if !p.blockedX && !p.blockedY {
			continue
		}
		for i := 0; i < 10; i++ {
			if p.blockedX {
				c := Cell{key.X*10 + 9, key.Y*10 + i}
				g.Obstacles[c] = true
				delete(g.voxels, c)
			}
			if p.blockedY {
				c := Cell{key.X*10 + i, key.Y*10 + 9}
				g.Obstacles[c] = true
				delete(g.voxels, c)
			}
		}
	}
}

// MeasuredHeight reports ramp and landing elevations only where LiDAR
// actually supports the ground cell.
func (g Grid) MeasuredHeight(at Point) (float64, bool) {
	if !at.Valid() || !g.Floor[cell(at)] || g.Obstacles[cell(at)] {
		return 0, false
	}
	if g.terrain == nil {
		return g.floorHeight, true
	}
	return g.terrain.height(at)
}

func (g Grid) HasRamp() bool { return g.terrain != nil }
