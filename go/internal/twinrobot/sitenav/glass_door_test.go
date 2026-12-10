package sitenav

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

// Go2 was between the table and the wide glass door. The operator rejected
// the confirmed model position (X 1.40, Z -2.04). Its exact true pose was
// not surveyed. Exercise both first localization and a subsequent attempt
// with the scan that was saved at the incorrect alignment.
func TestGlassDoorFalseLocalization(t *testing.T) {
	file, err := os.Open("testdata/glass-door-localization.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	data, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	var scene struct {
		Architecture, Furniture []Triangle
		Reference               []Surface
		Pose                    Pose
		Voxel                   []byte
	}
	if err := json.NewDecoder(data).Decode(&scene); err != nil {
		t.Fatal(err)
	}
	model, err := NewLayeredRoom(scene.Architecture, scene.Furniture)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 125000000)
	scene.Pose.Received, scene.Pose.Captured = now, now
	o := Observations{Pose: scene.Pose}
	if err := o.Receive(CloudTopic, scene.Voxel, true, now, now); err != nil {
		t.Fatal(err)
	}
	if err := o.SurfaceReady(now); err != nil {
		t.Fatal(err)
	}
	if len(scene.Reference) == 0 {
		t.Fatal("missing saved scan from the rejected alignment")
	}
	bad := Point{1.40, 2.04} // navigation Y is negative model Z
	for _, tc := range []struct {
		name string
		ref  []Surface
	}{{"fresh", nil}, {"saved incorrect alignment", scene.Reference}} {
		t.Run(tc.name, func(t *testing.T) {
			input := RegistrationInput{Pose: o.Pose, Cloud: o.Surfaces, ClearFloor: o.Grid.ObservedClearFloor(), Reference: tc.ref}
			fits, err := RegisterSurfaces(context.Background(), model, input)
			if err != nil {
				t.Fatal(err)
			}
			var tracker PoseTracker
			result := tracker.Update(o.Pose, o.Surfaces, fits, now)
			if i := result.Selected; i >= 0 && result.Fits[i].Pose.Position.Distance(bad) < .45 {
				t.Fatalf("selected the operator-rejected glass-door pose: %+v", result.Fits[i].Pose)
			}
			for _, fit := range fits {
				if fit.Pose.Position.Distance(bad) < .45 && fit.Pose.Coverage > .8 {
					t.Fatalf("reported %.0f%% coverage at the rejected pose (%d reference matches)", 100*fit.Pose.Coverage, fit.Reference)
				}
			}
		})
	}
}
