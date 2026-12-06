package sitenav

import (
	"compress/gzip"
	"encoding/json"
	"math"
	"os"
	"testing"
	"time"
)

// A recorded noisy G1 scan favored the wrong end of a row of desks, 1.57 m
// from its true pose. One wall plus a tabletop patch waived corroboration,
// even though another architectural fit explained the scan more closely.
func TestRecordedTabletopFitNeedsIndependentCorroboration(t *testing.T) {
	file, err := os.Open("testdata/g1-noisy-tabletop-match.json.gz")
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
		Input                   RegistrationInput
		Truth                   struct {
			Position Point
			Yaw      float64
		}
	}
	if err := json.NewDecoder(reader).Decode(&scene); err != nil {
		t.Fatal(err)
	}
	model, err := NewLayeredRoom(scene.Architecture, scene.Furniture)
	if err != nil {
		t.Fatal(err)
	}
	for _, camera := range []bool{false, true} {
		name := "unverified single view"
		if camera {
			name = "verified camera agrees"
		}
		t.Run(name, func(t *testing.T) {
			input := scene.Input
			if camera {
				input.Visual = &VisualHint{Position: scene.Truth.Position, Yaw: scene.Truth.Yaw}
			}
			fits, err := RegisterSurfaces(t.Context(), model, input)
			if err != nil {
				t.Fatal(err)
			}
			var tracker PoseTracker
			for packet := range 3 {
				result := tracker.Update(input.Pose, input.Cloud, fits, time.Now().Add(time.Duration(packet)*time.Second))
				if !camera {
					if result.Selected >= 0 {
						t.Fatalf("single-wall/tabletop evidence declared a pose without corroboration: %+v", result.Fits[result.Selected])
					}
					continue
				}
				if result.Selected < 0 {
					t.Fatal(result.Message)
				}
				fit := result.Fits[result.Selected].Pose
				if fit.Position.Distance(scene.Truth.Position) > .25 || math.Abs(math.Remainder(fit.Rotation+input.Pose.Yaw-scene.Truth.Yaw, 2*math.Pi)) > .1 {
					t.Fatalf("verified camera did not retain the correct measured pose: %+v", fit)
				}
			}
		})
	}
}
