package sitenav

import (
	"context"
	"math"
	"testing"
	"time"
)

func headingFixture(t *testing.T, islandMin, islandMax Point, divider bool) (*LayeredRoom, []RegistrationFit) {
	t.Helper()
	arch, _ := semanticFixture(t)
	arch = arch[:10] // Rectangular 6 m by 8 m shell, symmetric under a half turn.
	panel := func(a, b Point, h float64) []Triangle {
		return []Triangle{
			{{a.X, 0, -a.Y}, {b.X, 0, -b.Y}, {b.X, h, -b.Y}},
			{{a.X, 0, -a.Y}, {b.X, h, -b.Y}, {a.X, h, -a.Y}},
		}
	}
	if divider {
		arch = append(arch, panel(Point{0, 4}, Point{6, 4}, 2)...)
	}
	var island []Triangle
	if islandMin != islandMax {
		corners := []Point{islandMin, {islandMax.X, islandMin.Y}, islandMax, {islandMin.X, islandMax.Y}}
		for i, p := range corners {
			island = append(island, panel(p, corners[(i+1)%len(corners)], .96)...)
		}
	}
	model, err := NewLayeredRoom(arch, island)
	if err != nil {
		t.Fatal(err)
	}
	return &model, []RegistrationFit{
		{Pose: PoseCandidate{Position: Point{2, 3}}, Plausible: true},
		{Pose: PoseCandidate{Position: Point{4, 5}, Rotation: math.Pi}, Plausible: true},
	}
}

func TestLocalizationHeadingsPreferVisibleIslandEnd(t *testing.T) {
	model, fits := headingFixture(t, Point{1.35, 2.4}, Point{2.65, 4.8}, false)
	fits[0].Pose.Position, fits[1].Pose.Position = Point{2, 1}, Point{4, 7}
	// With the robot facing thirty degrees left of odometry +X, a further
	// sixty-degree turn faces the island end under the first hypothesis.
	offsets := []float64{0, math.Pi / 3, -math.Pi / 3}
	scores := ScoreLocalizationHeadings(model, fits, math.Pi/6, offsets)
	if len(scores) != 3 || scores[1] <= .10 || scores[1] <= scores[0] || scores[1] <= scores[2] || scores[1] > 1 {
		t.Fatalf("expected broad island end to favor the left look, got %v", scores)
	}
	// The look changes sides with the robot's yaw. The scan fit rotations
	// describe an odometry-to-site transform, not the heading of its camera.
	scores = ScoreLocalizationHeadings(model, fits, 5*math.Pi/6, offsets)
	if len(scores) != 3 || scores[2] <= scores[1] || scores[2] <= scores[0] {
		t.Fatalf("expected island look on the right, got %v", scores)
	}
}

func TestLocalizationHeadingsDemandVisibleBroadDifferences(t *testing.T) {
	for _, tt := range []struct {
		name    string
		low, hi Point
		divider bool
	}{
		{name: "symmetric room"},
		{name: "island occluded by divider", low: Point{1.35, 5.4}, hi: Point{2.65, 7.8}, divider: true},
		{name: "thin clutter viewed end on", low: Point{1.98, 5.4}, hi: Point{2.02, 7.8}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			model, fits := headingFixture(t, tt.low, tt.hi, tt.divider)
			if scores := ScoreLocalizationHeadings(model, fits, 0, []float64{math.Pi / 2}); scores != nil {
				t.Fatalf("map predicted a distinguishing look: %v", scores)
			}
		})
	}
}

func TestLocalizationHeadingsRequireDistinctPlausibleFits(t *testing.T) {
	model, fits := headingFixture(t, Point{1.35, 5.4}, Point{2.65, 7.8}, false)
	fits[1].Plausible = false
	if scores := ScoreLocalizationHeadings(model, fits, 0, []float64{math.Pi / 2}); scores != nil {
		t.Fatalf("rejected fit contributed to score: %v", scores)
	}
	fits[1] = fits[0]
	fits[1].Pose.Position.X += .05
	if scores := ScoreLocalizationHeadings(model, fits, 0, []float64{math.Pi / 2}); scores != nil {
		t.Fatalf("duplicate fit contributed to score: %v", scores)
	}
}

func TestLocalizationHeadingsIgnoreCostOutlier(t *testing.T) {
	model, fits := headingFixture(t, Point{1.35, 5.4}, Point{2.65, 7.8}, false)
	fits[0].Cost, fits[1].Cost = .02, .023
	offsets := []float64{math.Pi / 2}
	if scores := ScoreLocalizationHeadings(model, fits, 0, offsets); len(scores) != 1 || scores[0] <= 0 {
		t.Fatalf("a competitive alternative should distinguish the island view: %v", scores)
	}
	fits[1].Valid, fits[1].Cost = true, .04
	duplicate := fits[0]
	duplicate.Pose.Position.X += .05
	if scores := ScoreLocalizationHeadings(model, []RegistrationFit{fits[0], duplicate, fits[1]}, 0, offsets); scores != nil {
		t.Fatalf("a duplicate and an expensive outlier steered the look: %v", scores)
	}
}

func TestLocalizationLookAtMissingIslandLeavesRoomAmbiguous(t *testing.T) {
	model, _ := headingFixture(t, Point{1.35, 2.4}, Point{2.65, 4.8}, false)
	arch, _ := semanticFixture(t)
	// The live scan sees the symmetric rectangular shell. The island exists
	// only in the saved room, so a new heading still sees the same walls.
	fullScan := fixtureSurfaceCloud(t, arch[:10], Point{2, 1}, 0)
	now := time.Now()
	var tracker PoseTracker
	for i, yaw := range []float64{0, math.Pi / 2} {
		pose := Pose{Yaw: yaw}
		cloud := fullScan
		if i == 0 {
			// The second view contributes a fresh band of wall returns.
			cloud.Surfaces = nil
			for _, surface := range fullScan.Surfaces {
				if surface.Position.Z < .4 {
					cloud.Surfaces = append(cloud.Surfaces, surface)
				}
			}
		}
		fits, err := RegisterSurfaces(context.Background(), *model, RegistrationInput{Cloud: cloud, Pose: pose})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if scores := ScoreLocalizationHeadings(model, fits, yaw, []float64{math.Pi / 2}); len(scores) != 1 || scores[0] <= 0 {
				t.Fatalf("saved island did not predict an informative look: %v", scores)
			}
		}
		result := tracker.Update(pose, cloud, fits, now.Add(time.Duration(i)*time.Second))
		if result.IndependentViews != i+1 {
			t.Fatalf("expected %d independent views, got %d", i+1, result.IndependentViews)
		}
		if result.Selected >= 0 {
			t.Fatalf("missing island resolved the symmetric room at yaw %v: %+v", yaw, result.Fits[result.Selected])
		}
	}
}

func TestWallLookPrefersAnotherVisibleWall(t *testing.T) {
	m, _ := headingFixture(t, Point{}, Point{}, false)
	// Looking east sees the same north-south wall. The south wall is closer
	// than the north wall and offers an independent architectural direction.
	fit := RegistrationFit{Pose: PoseCandidate{Position: Point{3, 2}}, WallDirections: 1, wallDirection: Point{0, 1}}
	scores := m.WallLookScores(fit, 0, []float64{0, math.Pi / 2, -math.Pi / 2})
	if len(scores) != 3 || scores[2] <= scores[0] || scores[2] <= scores[1] {
		t.Fatalf("wall scores %v", scores)
	}
	m, _ = headingFixture(t, Point{.5, .6}, Point{5.5, 1.1}, false)
	scores = m.WallLookScores(fit, 0, []float64{0, math.Pi / 2, -math.Pi / 2})
	// The furniture blocks the lower height band toward the near wall.
	if scores[2] >= .5 {
		t.Fatalf("scored obstructed furniture as another wall: %v", scores)
	}
}
