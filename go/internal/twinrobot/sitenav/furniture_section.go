package sitenav

type furnitureContour []Point

// Slice the furniture at the measured torso height. RoomPlan exports a solid
// table as a closed box. A tabletop above Go2 or a single open face does not
// enclose its position. The same mesh is available in older room exports.
func furnitureSection(mesh []Triangle, height float64) []furnitureContour {
	next := make(map[Point]Point)
	degree := make(map[Point]int)
	for _, t := range mesh {
		var ends [2]Point
		n := 0
		for i, a := range t {
			b := t[(i+1)%3]
			if (a.Y < height) == (b.Y < height) {
				continue
			}
			end := 0
			if a.Y > b.Y {
				a, b = b, a
				end = 1
			}
			// Interpolate shared edges in the same order in both triangles.
			if height == b.Y {
				ends[end] = Point{b.X, -b.Z}
			} else {
				u := (height - a.Y) / (b.Y - a.Y)
				ends[end] = Point{a.X + u*(b.X-a.X), -(a.Z + u*(b.Z-a.Z))}
			}
			n++
		}
		if n != 2 || ends[0] == ends[1] {
			continue
		}
		degree[ends[0]]++
		degree[ends[1]]++
		next[ends[0]] = ends[1]
	}

	var contours []furnitureContour
	for start := range next {
		var contour furnitureContour
		for p := start; ; {
			q, ok := next[p]
			if !ok || degree[p] != 2 {
				break
			}
			delete(next, p)
			contour = append(contour, p)
			if q == start {
				if len(contour) >= 3 {
					contours = append(contours, contour)
				}
				break
			}
			p = q
		}
	}
	return contours
}

func insideFurniture(contours []furnitureContour, p Point) bool {
	winding := 0
	for _, contour := range contours {
		a := contour[len(contour)-1]
		for _, b := range contour {
			if (a.Y > p.Y) != (b.Y > p.Y) {
				x := a.X + (p.Y-a.Y)*(b.X-a.X)/(b.Y-a.Y)
				if x > p.X {
					if b.Y > a.Y {
						winding++
					} else {
						winding--
					}
				}
			}
			a = b
		}
	}
	return winding != 0
}
