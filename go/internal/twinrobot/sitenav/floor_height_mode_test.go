package sitenav

import (
	"math"
	"testing"
)

// Assign each height to its own 10 cm column in the floor estimator's
// annulus, cycling quadrants so equal-height samples surround the robot.
func floorColumns(heights []float64) []Vertex {
	var points []Vertex
	for x := .05; x < 1.5; x += CellSize {
		for y := .05; y < 1.5; y += CellSize {
			if distance := math.Hypot(x, y); distance < .35 || distance > 1.5 {
				continue
			}
			for _, c := range []Point{{x, y}, {-x, y}, {-x, -y}, {x, -y}} {
				if len(points) == len(heights) {
					return points
				}
				points = append(points, Vertex{c.X, c.Y, heights[len(points)]})
			}
		}
	}
	return points
}

func TestFloorHeightUsesSurfaceWithinSkewedBand(t *testing.T) {
	// Actual counts from 609 column tops in a stationary Go2 scan. The
	// +2.5 cm band's extra raised returns previously shifted the reference
	// upward even though 498 columns measured the floor at -2.5 cm.
	var heights []float64
	for _, layer := range []struct {
		z     float64
		count int
	}{{-.075, 34}, {-.025, 498}, {.025, 22}, {.075, 44}, {.125, 7}, {.175, 4}} {
		for range layer.count {
			heights = append(heights, layer.z)
		}
	}
	points := floorColumns(heights)
	floor, err := observedFloorHeight(points, Point{})
	if len(points) != 609 || err != nil || floor != -.025 {
		t.Fatalf("floor from %d columns = %v, %v", len(points), floor, err)
	}
	// At the corrected reference, one voxel below the floor is within the
	// existing level tolerance. The occupied return 10 cm above it, a
	// separate 20 cm drop and the unsampled adjacent cell must still block.
	points = append(points, Vertex{2.05, 2.05, -.075}, Vertex{2.25, 2.05, .075})
	for _, c := range []Cell{{30, 30}, {31, 30}, {30, 31}, {31, 31}} {
		p := center(c)
		points = append(points, Vertex{p.X, p.Y, -.225})
	}
	g := navigationGrid(points, floor)
	if !g.Floor[Cell{20, 20}] || !g.Obstacles[Cell{22, 20}] || !g.Obstacles[Cell{30, 30}] || g.Floor[Cell{21, 20}] {
		t.Fatal("corrected reference misclassified a level return, raised obstacle, drop or missing cell")
	}
}

func TestFloorHeightRechecksEvidenceAtSelectedHeight(t *testing.T) {
	for _, mode := range []string{"fraction", "quadrant", "competing"} {
		t.Run(mode, func(t *testing.T) {
			points := floorColumns(make([]float64, 500))
			for i := range points {
				switch mode {
				case "fraction":
					// A single intermediate return lets one band span two
					// shelves. Neither shelf has the required 60% support.
					points[i].Z = -.05
					if i == 260 {
						points[i].Z = 0
					} else if i > 260 {
						points[i].Z = .05
					}
				case "quadrant":
					points[i].Z = -.05
					if points[i].X < 0 && points[i].Y < 0 {
						points[i].Z = .05
					}
					points[0].Z = 0
				case "competing":
					if i >= 300 {
						points[i].Z = .15
					}
				}
			}
			if height, err := observedFloorHeight(points, Point{}); err == nil {
				t.Fatalf("accepted unsupported floor at %v", height)
			}
		})
	}
}
