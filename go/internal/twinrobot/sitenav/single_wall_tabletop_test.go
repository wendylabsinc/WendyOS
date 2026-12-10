package sitenav

import (
	"math"
	"testing"
	"time"
)

// A measured tabletop footprint can rank positions along one wall. It must
// not grant the independent architectural evidence that wall registration
// otherwise requires. Packet repetition must not waive that requirement.
func TestSingleWallTabletopNeedsIndependentCorroboration(t *testing.T) {
	arch, _ := semanticFixture(t)
	arch = arch[:4] // floor and one architectural wall
	position, angle := Point{1.6, 3.1}, .4
	cloud := fixtureSurfaceCloud(t, arch, position, angle)
	furniture := horizontalRectangle(1.1, 1.5, .8, 1.5, .74)
	model, err := NewLayeredRoom(arch, furniture)
	if err != nil {
		t.Fatal(err)
	}
	s, c := math.Sincos(-angle)
	var measured []Vertex
	for i := range 8 {
		for j := range 15 {
			if (i+j)%2 != 0 {
				continue
			}
			x, y := 1.15+float64(i)*.1-position.X, 1.55+float64(j)*.1-position.Y
			measured = append(measured, Vertex{c*x - s*y, s*x + c*y, .74})
		}
	}
	cloud.Surfaces = append(cloud.Surfaces, ExtractSurfaces(measured, 0).Surfaces...)
	for _, camera := range []bool{false, true} {
		name := "unverified tabletop"
		if camera {
			name = "verified camera agrees"
		}
		t.Run(name, func(t *testing.T) {
			input := RegistrationInput{Cloud: cloud}
			if camera {
				input.Visual = &VisualHint{Position: position, Yaw: angle}
			}
			fits, err := RegisterSurfaces(t.Context(), model, input)
			if err != nil {
				t.Fatal(err)
			}
			var tracker PoseTracker
			for packet := range 3 {
				result := tracker.Update(Pose{}, cloud, fits, time.Now().Add(time.Duration(packet)*time.Second))
				if !camera {
					if result.Selected >= 0 {
						fit := result.Fits[result.Selected]
						t.Fatalf("one-wall tabletop evidence waived independent corroboration: walls=%d directions=%d needs=%v pose=%+v", fit.WallDirections, fit.Directions, fit.NeedsCorroboration, fit.Pose)
					}
					continue
				}
				if result.Selected < 0 {
					t.Fatal(result.Message)
				}
				fit := result.Fits[result.Selected]
				if fit.Pose.Position.Distance(position) > .1 || math.Abs(math.Remainder(fit.Pose.Rotation-angle, 2*math.Pi)) > .1 {
					t.Fatalf("camera-supported measured pose was lost: %+v", fit.Pose)
				}
			}
		})
	}
}
