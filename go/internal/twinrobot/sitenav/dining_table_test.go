package sitenav

import (
	"compress/gzip"
	"encoding/json"
	"math"
	"os"
	"testing"
	"time"
)

// The operator saw Go2 on open floor while the twin placed it inside Table0.
// Replay a subsequent stationary scan with the mesh and saved reference from that room.
func TestDiningTableFalseAlignment(t *testing.T) {
	file, err := os.Open("testdata/dining-table-localization.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var scene struct {
		Architecture, Furniture []Triangle
		Chairs                  []ChairVolume
		Input                   RegistrationInput
	}
	if err := json.NewDecoder(reader).Decode(&scene); err != nil {
		t.Fatal(err)
	}
	room, err := NewLayeredRoom(scene.Architecture, scene.Furniture)
	if err != nil {
		t.Fatal(err)
	}
	room, err = room.WithChairs(scene.Chairs)
	if err != nil {
		t.Fatal(err)
	}
	// Table0 footprint measured from the saved mesh, in site X, -Z.
	insideTable := func(p Point) bool {
		dx, dy := p.X-2.80783, p.Y-.91912
		x, y := .80944*dx-.58720*dy, .58720*dx+.80944*dy
		return x > -.738 && x < .738 && y > -.675 && y < .675
	}
	prior := PoseCandidate{Position: Point{2.218, 1.029}, Rotation: .738 - scene.Input.Pose.Yaw}
	bodyHeight := room.Base.FloorY + scene.Input.Pose.Height - scene.Input.Cloud.Floor
	if !insideFurniture(furnitureSection(scene.Furniture, bodyHeight), prior.Position) {
		t.Fatal("the reported Go2 position lies inside the dining table at torso height")
	}
	for _, track := range []bool{false, true} {
		var fits []RegistrationFit
		if track {
			fits, err = TrackSurfaces(t.Context(), room, scene.Input, prior)
		} else {
			fits, err = RegisterSurfaces(t.Context(), room, scene.Input)
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range fits {
			if (f.Valid || f.Plausible) && insideTable(f.Pose.Position) {
				t.Fatalf("tracking=%v accepted a dining-table position %+v", track, f.Pose.Position)
			}
		}
	}
}

// The same asymmetric walls give a strong pose on each side of the table
// boundary. Only the position on open floor should be offered for alignment.
func TestAutomaticAlignmentBesideDiningTable(t *testing.T) {
	arch, furniture := semanticFixture(t)
	room, err := NewLayeredRoom(arch, furniture)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		position Point
		want     bool
	}{{"inside", Point{1.75, 5.5}, false}, {"beside", Point{2.9, 5.5}, true}} {
		t.Run(tc.name, func(t *testing.T) {
			const yaw = .7
			input := RegistrationInput{Pose: Pose{Height: .33}, Cloud: fixtureSurfaceCloud(t, arch, tc.position, yaw)}
			fits, err := RegisterSurfaces(t.Context(), room, input)
			if err != nil {
				t.Fatal(err)
			}
			var tracker PoseTracker
			r := tracker.Update(input.Pose, input.Cloud, fits, time.Now())
			if !tc.want {
				if r.Selected >= 0 {
					t.Fatalf("confirmed pose despite the conflicting furniture: %+v", r.Fits[r.Selected].Pose)
				}
				return
			}
			if r.Selected < 0 {
				t.Fatal(r.Message)
			}
			got := r.Fits[r.Selected].Pose
			if got.Position.Distance(tc.position) > .15 || math.Abs(math.Remainder(got.Rotation-yaw, 2*math.Pi)) > .08 {
				t.Fatalf("incorrect open-floor pose: %+v", got)
			}
		})
	}
}

func TestOpenFurnitureSectionDoesNotEncloseGo2(t *testing.T) {
	_, furniture := semanticFixture(t)
	center := Point{1.75, 5.5}
	// Remove one side of the four-sided mesh. The remaining faces still
	// contribute to scan matching, but cannot establish a solid interior.
	if insideFurniture(furnitureSection(furniture[2:], .33), center) {
		t.Fatal("an open furniture mesh enclosed the robot")
	}
	if insideFurniture(furnitureSection(furniture, .85), center) {
		t.Fatal("a surface below the robot enclosed it")
	}
}
