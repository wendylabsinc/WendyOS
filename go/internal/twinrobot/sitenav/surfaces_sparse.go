package sitenav

import "math"

// Sparse vertical rings can corroborate an otherwise thin height-band sample.
// Every return in the vertical neighborhood must fit one near-vertical plane;
// callers still emit only measured columns from the original height band.
func sparseVerticalSupport(points []Vertex, floor float64) map[Cell]bool {
	columns := map[Cell][]Vertex{}
	for _, p := range points {
		if !finite(p.X) || !finite(p.Y) || !finite(p.Z) || p.Z < floor+.10 || p.Z > floor+2.6 {
			continue
		}
		k := cell(Point{p.X, p.Y})
		columns[k] = append(columns[k], p)
	}
	accepted := map[Cell]bool{}
	for key := range columns {
		var observed []Vertex
		var cells []Point
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				if dx*dx+dy*dy > 20 {
					continue
				}
				if values, ok := columns[Cell{key.X + dx, key.Y + dy}]; ok {
					cells = append(cells, Point{float64(dx) * CellSize, float64(dy) * CellSize})
					observed = append(observed, values...)
				}
			}
		}
		along, planar := planarWallDirection(cells)
		if !planar || len(observed) < 12 {
			continue
		}
		// Three 10 cm height groups with at least one unused bin between
		// selected groups must each have substantial measured width. This
		// guarantees at least 10 cm separation, not 20 cm, at bin edges.
		// A horizontal edge plus isolated tall clutter is insufficient.
		groups := map[int]map[Cell]bool{}
		for _, p := range observed {
			group := int(math.Floor((p.Z - floor) / .10))
			if groups[group] == nil {
				groups[group] = map[Cell]bool{}
			}
			groups[group][cell(Point{p.X, p.Y})] = true
		}
		var heights []int
		for group, values := range groups {
			if len(values) < 4 {
				continue
			}
			lo, hi := math.Inf(1), math.Inf(-1)
			for k := range values {
				p := center(k)
				v := p.X*along.X + p.Y*along.Y
				lo = math.Min(lo, v)
				hi = math.Max(hi, v)
			}
			if hi-lo >= .30-1e-6 {
				heights = append(heights, group)
			}
		}
		three := false
		for _, a := range heights {
			for _, b := range heights {
				for _, c := range heights {
					if b-a >= 2 && c-b >= 2 {
						three = true
					}
				}
			}
		}
		if !three {
			continue
		}
		var mean [3]float64
		for _, p := range observed {
			mean[0] += p.X
			mean[1] += p.Y
			mean[2] += p.Z
		}
		for i := range mean {
			mean[i] /= float64(len(observed))
		}
		var covariance [3][3]float64
		for _, p := range observed {
			v := [3]float64{p.X - mean[0], p.Y - mean[1], p.Z - mean[2]}
			for i := range 3 {
				for j := range 3 {
					covariance[i][j] += v[i] * v[j] / float64(len(observed))
				}
			}
		}
		values, vectors := sparseSymmetricEigen(covariance)
		smallest, largest := 0, 0
		for i := 1; i < 3; i++ {
			if values[i] < values[smallest] {
				smallest = i
			}
			if values[i] > values[largest] {
				largest = i
			}
		}
		middle := 3 - smallest - largest
		if smallest == largest || middle < 0 || middle > 2 || values[smallest] > .06*.06 || values[middle] < .05*.05 {
			continue
		}
		normal := [3]float64{vectors[0][smallest], vectors[1][smallest], vectors[2][smallest]}
		if math.Abs(normal[2]) > .10 {
			continue
		}
		fits := true
		for _, p := range observed {
			residual := (p.X-mean[0])*normal[0] + (p.Y-mean[1])*normal[1] + (p.Z-mean[2])*normal[2]
			if math.Abs(residual) > .12 {
				fits = false
				break
			}
		}
		if fits {
			accepted[key] = true
		}
	}
	return accepted
}

// Jacobi diagonalization of the full 3D covariance; columns hold eigenvectors.
func sparseSymmetricEigen(a [3][3]float64) ([3]float64, [3][3]float64) {
	vectors := [3][3]float64{{1, 0, 0}, {0, 1, 0}, {0, 0, 1}}
	for step := 0; step < 24; step++ {
		p, q := 0, 1
		for i := 0; i < 3; i++ {
			for j := i + 1; j < 3; j++ {
				if math.Abs(a[i][j]) > math.Abs(a[p][q]) {
					p, q = i, j
				}
			}
		}
		if math.Abs(a[p][q]) < 1e-12 {
			break
		}
		angle := .5 * math.Atan2(2*a[p][q], a[q][q]-a[p][p])
		s, c := math.Sincos(angle)
		for i := range 3 {
			ap, aq := a[i][p], a[i][q]
			a[i][p] = c*ap - s*aq
			a[i][q] = s*ap + c*aq
		}
		for j := range 3 {
			ap, aq := a[p][j], a[q][j]
			a[p][j] = c*ap - s*aq
			a[q][j] = s*ap + c*aq
		}
		for i := range 3 {
			vp, vq := vectors[i][p], vectors[i][q]
			vectors[i][p] = c*vp - s*vq
			vectors[i][q] = s*vp + c*vq
		}
	}
	return [3]float64{a[0][0], a[1][1], a[2][2]}, vectors
}
