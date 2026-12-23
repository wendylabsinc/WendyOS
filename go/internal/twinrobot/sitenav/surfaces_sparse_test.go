package sitenav

import (
	"math"
	"testing"
)

func TestSparseSupportIsLocalToRequestedColumnAndScan(t *testing.T) {
	const floor = 1.25
	var points []Vertex
	for i := -6; i <= 6; i++ {
		x := (float64(i) + .5) * CellSize
		for _, z := range []float64{.7, 1.5, 2.4} {
			points = append(points, Vertex{x, .05, floor + z})
			if z < 2 { // This second strip has too few height groups.
				points = append(points, Vertex{x, 2.05, floor + z})
			}
		}
	}
	wall, strip := cell(Point{.05, .05}), cell(Point{.05, 2.05})
	for _, order := range [][]Cell{{wall, strip}, {strip, wall}} {
		support := sparseSupport{points: points, floor: floor}
		for i, k := range order {
			if support.has(k) != (k == wall) || len(support.checked) != i+1 {
				t.Fatalf("unexpected sparse support after checking %v: %v", k, support.checked)
			}
		}
		if !support.has(wall) || support.has(strip) || len(support.checked) != 2 {
			t.Fatal("support changed between height bands")
		}
	}
	// A later scan can remove the ring that supported the first wall.
	next := sparseSupport{floor: floor}
	for _, p := range points {
		if p.Z < floor+2 {
			next.points = append(next.points, p)
		}
	}
	if next.has(wall) {
		t.Fatal("earlier support leaked into a different scan")
	}
}

func TestSparseVerticalRingsRequireMeasuredTwoDimensionalPlane(t *testing.T) {
	for _, kind := range []string{"wall", "table", "sloped edge", "edge and spikes", "stacked planar shelves", "thick clutter"} {
		t.Run(kind, func(t *testing.T) {
			var points []Vertex
			for i := 0; i <= 30; i++ {
				for j, z := range []float64{.7, 1.5, 2.4} {
					x, y := float64(i)*.05, 1.05
					switch kind {
					case "table":
						z = .7
						y += float64(j) * .05
					case "sloped edge":
						z = .5 + x*.8
					case "edge and spikes":
						if j > 0 && i != 15 {
							continue
						}
					case "thick clutter":
						y += float64((i+j)%3) * .10
					}
					points = append(points, Vertex{x, y, z})
				}
			}
			cloud := ExtractSurfaces(points, 0)
			count := 0
			for _, p := range cloud.Surfaces {
				if !p.Horizontal {
					count++
				}
				if p.Position.Z != .7 && p.Position.Z != 1.5 {
					t.Fatal("invented unmeasured support-band height")
				}
			}
			want := kind == "wall" || kind == "stacked planar shelves"
			if (count > 0) != want {
				t.Fatalf("kind%s vertical%d", kind, count)
			}
			// Coplanar shelf fronts remain geometrically ambiguous; unchanged
			// registration classes/corroboration must resolve architecture.
		})
	}
}

func TestSparseVerticalPlaneUsesFullThreeDimensionalFit(t *testing.T) {
	for _, angle := range []float64{0, .37, 1.2, 2.4} {
		for _, shift := range []float64{0, .035, .095} {
			for _, kind := range []string{"wall", "tilted plane", "outlier"} {
				t.Run(kind, func(t *testing.T) {
					var points []Vertex
					c, s := math.Cos(angle), math.Sin(angle)
					origin := Point{.65, -.35}
					for i := -15; i <= 15; i++ {
						for _, height := range []float64{.7, 1.5, 2.4} {
							along, cross := float64(i)*.05, 0.
							if kind == "tilted plane" {
								cross = .30 * height
							}
							points = append(points, Vertex{origin.X + c*along - s*cross, origin.Y + s*along + c*cross, height + shift})
						}
					}
					if kind == "outlier" {
						points = append(points, Vertex{origin.X - .25*s, origin.Y + .25*c, 1.8})
					}
					support := sparseSupport{points: points}
					if accepted := support.has(cell(origin)); accepted != (kind == "wall") {
						t.Fatalf("angle%v shift%v kind%s accepted%v", angle, shift, kind, accepted)
					}
				})
			}
		}
	}
}
