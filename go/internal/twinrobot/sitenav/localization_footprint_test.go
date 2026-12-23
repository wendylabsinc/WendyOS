package sitenav

import (
	"math"
	"testing"
	"time"
)

func TestRaisedFootprintsDistinguishMatchingOuterWalls(t *testing.T) {
	architecture, _ := semanticFixture(t)
	room, err := NewLayeredRoom(architecture, nil)
	if err != nil {
		t.Fatal(err)
	}
	position := Point{1.4, 2.7}
	// The tall surfaces only describe the rectangular shell. Low returns
	// also trace the internal L-shaped partition in one corner.
	input := RegistrationInput{Cloud: fixtureSurfaceCloud(t, architecture[:10], position, 0)}
	selected := func() *RegistrationFit {
		fits, err := RegisterSurfaces(t.Context(), room, input)
		if err != nil {
			t.Fatal(err)
		}
		var tracker PoseTracker
		result := tracker.Update(input.Pose, input.Cloud, fits, time.Now())
		if result.Selected < 0 {
			return nil
		}
		return &result.Fits[result.Selected]
	}
	if fit := selected(); fit != nil {
		t.Fatalf("outer walls alone selected %+v", fit.Pose)
	}
	var grid Grid
	grid.voxels = map[Cell][]obstacleVoxel{}
	grid.returnHeights = map[obstacleVoxel]float64{}
	grid.Obstacles = map[Cell]bool{}
	for i := range 20 {
		d := float64(i)*.1 + .05
		grid.addObstacleVoxel(Point{4 + d - position.X, 4 - position.Y}, .05, .2)
		grid.addObstacleVoxel(Point{4 - position.X, 4 + d - position.Y}, .05, .25)
	}
	input.Obstacles = grid.LocalizationObstacles()
	fit := selected()
	if fit == nil || fit.Pose.Position.Distance(position) > .15 || math.Abs(fit.Pose.Rotation) > .08 {
		t.Fatalf("partition footprints did not resolve the correct pose: %+v", fit)
	}
}

func TestWallThroughClearPatchRejectsOtherwiseStrongFit(t *testing.T) {
	architecture, _ := semanticFixture(t)
	room, err := NewLayeredRoom(architecture, nil)
	if err != nil {
		t.Fatal(err)
	}
	position := Point{2.1, 3.2}
	input := RegistrationInput{Cloud: fixtureSurfaceCloud(t, architecture, position, 0)}
	for i := range 40 {
		input.Obstacles = append(input.Obstacles, Point{.1*float64(i) - position.X, -position.Y})
	}
	// Most observed floor lies elsewhere. A local strip of open floor
	// cuts across the modeled partition at Y=4 in the disputed pose.
	for x := 12; x < 36; x++ {
		for y := 3; y < 70; y++ {
			input.ClearFloor = append(input.ClearFloor, Point{float64(x)*.1 + .05 - position.X, float64(y)*.1 + .05 - position.Y})
		}
	}
	for _, crossing := range []bool{false, true} {
		if crossing {
			for x := 45; x < 56; x++ {
				for y := 37; y < 43; y++ {
					input.ClearFloor = append(input.ClearFloor, Point{float64(x)*.1 + .05 - position.X, float64(y)*.1 + .05 - position.Y})
				}
			}
		}
		fits, err := TrackSurfaces(t.Context(), room, input, PoseCandidate{Position: position})
		if err != nil {
			t.Fatal(err)
		}
		_, ok := SelectTrackingFit(fits, PoseCandidate{Position: position})
		if ok == crossing {
			t.Fatalf("crossing=%t, accepted=%t, best=%+v reason=%q", crossing, ok, fits[0].Pose, fits[0].Rejection)
		}
	}
}
