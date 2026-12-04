package sitenav

import (
	"context"
	"math"
	"testing"
	"time"
)

func horizontalRectangle(x, y, width, depth, height float64) []Triangle {
	a, b := Vertex{x, height, -y}, Vertex{x + width, height, -y}
	c, d := Vertex{x + width, height, -(y + depth)}, Vertex{x, height, -(y + depth)}
	return []Triangle{{a, b, c}, {a, c, d}}
}

func TestFurnitureInSymmetricRoom(t *testing.T) {
	arch, _ := semanticFixture(t)
	arch = arch[:10] // rectangular shell; the walls also fit after a half turn
	position, rotation := Point{1.6, 3.1}, .4
	walls := fixtureSurfaceCloud(t, arch, position, rotation)
	for _, tc := range []struct {
		name                 string
		height, width, depth float64
		duplicate            bool
		wantPose             bool
	}{
		{"dining table", .74, 1.5, .8, false, true},
		{"kitchen countertop", .95, 2.1, .65, false, true},
		{"identical opposite tables", .74, 1.5, .8, true, false},
		{"unmapped table", .74, 1.5, .8, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x, y := 1.1, 5.
			mesh := horizontalRectangle(x, y, tc.width, tc.depth, tc.height)
			if tc.duplicate {
				mesh = append(mesh, horizontalRectangle(6-x-tc.width, 8-y-tc.depth, tc.width, tc.depth, tc.height)...)
			}
			if tc.name == "unmapped table" {
				mesh = nil
			}
			room, err := NewLayeredRoom(arch, mesh)
			if err != nil {
				t.Fatal(err)
			}
			// A low scanner sees separated returns on the top. No box sides,
			// underside or filled volume are synthesized from those returns.
			s, c := math.Sincos(-rotation)
			var returns []Vertex
			for i := 0; float64(i)*.1 < tc.width; i++ {
				for j := 0; float64(j)*.1 < tc.depth; j++ {
					if (i+j)%2 != 0 {
						continue
					}
					dx, dy := x+.05+float64(i)*.1-position.X, y+.05+float64(j)*.1-position.Y
					returns = append(returns, Vertex{c*dx - s*dy, s*dx + c*dy, tc.height})
				}
			}
			cloud := ExtractSurfaces(returns, 0)
			if len(cloud.Surfaces) < 8 {
				t.Fatal("lost the measured top")
			}
			cloud.Surfaces = append(cloud.Surfaces, walls.Surfaces...)
			fits, err := RegisterSurfaces(context.Background(), room, RegistrationInput{Cloud: cloud})
			if err != nil {
				t.Fatal(err)
			}
			var tracker PoseTracker
			result := tracker.Update(Pose{}, cloud, fits, time.Now())
			if !tc.wantPose {
				if result.Selected >= 0 {
					t.Fatalf("ambiguous furniture selected %+v", result.Fits[result.Selected].Pose)
				}
				return
			}
			if result.Selected < 0 {
				t.Fatal(result.Message)
			}
			fit := result.Fits[result.Selected]
			if fit.Furniture < 8 || fit.Pose.Position.Distance(position) > .2 || math.Abs(math.Remainder(fit.Pose.Rotation-rotation, 2*math.Pi)) > .08 {
				t.Fatalf("wrong pose or missing measured furniture: %+v, furniture=%d", fit.Pose, fit.Furniture)
			}
		})
	}
}

func TestFurniturePatchRequiresLevelArea(t *testing.T) {
	for _, shape := range []string{"narrow strip", "rising surface", "flat counter"} {
		t.Run(shape, func(t *testing.T) {
			var raw []Vertex
			for x := range 16 {
				for y := range 6 {
					if shape == "narrow strip" && y > 0 {
						continue
					}
					h := .8
					if shape == "rising surface" {
						h += .05 * float64(x/3)
					}
					raw = append(raw, Vertex{.1*float64(x) + .05, .1*float64(y) + .05, h})
				}
			}
			cloud := ExtractSurfaces(raw, 0)
			got := furniturePatches(cloud.Surfaces, Pose{}, 0)
			if (len(got) > 0) != (shape == "flat counter") {
				t.Fatalf("%s produced %d furniture patches", shape, len(got))
			}
		})
	}
}

func TestCounterInteriorCannotFixPositionAlongAWall(t *testing.T) {
	arch, _ := semanticFixture(t)
	room, err := NewLayeredRoom(arch, horizontalRectangle(0, 0, 5, 3, .95))
	if err != nil {
		t.Fatal(err)
	}
	var patch furniturePatch
	for x := range 4 {
		for y := range 4 {
			patch = append(patch, Vertex{float64(x) * .1, float64(y) * .1, .95})
		}
	}
	position := Point{2, 1}
	patches := []furniturePatch{patch}
	first, _ := room.patchAgreement(patches, position, 1, 0)
	if first < .99 || room.constrainsAlongWall(patches, position, Point{1, 0}, 1, 0, first) {
		t.Fatal("a patch in the middle of a long uniform counter supplied a location along its length")
	}
}
