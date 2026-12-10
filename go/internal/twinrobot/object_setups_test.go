package twinrobot

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// Grounding DINO boxes and independent MuJoCo range scans from recall_setups.py.
// Only the scorer uses the box's true dimensions and position.
func TestObjectLocalizationAcrossSetups(t *testing.T) {
	var setups []struct {
		Boxes                [][4]float64
		Origin, Center, Half [2]float64
		Points               [][3]float64
		Yaw                  float64
	}
	data, err := os.ReadFile("testdata/recall-setups.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &setups); err != nil || len(setups) < 10 {
		t.Fatal("invalid setups", err, len(setups))
	}
	for i, setup := range setups {
		t.Run(fmt.Sprintf("setup-%02d", i+1), func(t *testing.T) {
			r, _ := readySiteRobot()
			pose := &r.observed.Pose
			pose.Position = sitenav.Point{X: setup.Origin[0], Y: setup.Origin[1]}
			pose.Height = .34
			pose.Yaw = setup.Yaw
			for _, p := range setup.Points {
				r.observed.Surfaces.Rejected = append(r.observed.Surfaces.Rejected, sitenav.Vertex{X: p[0], Y: p[1], Z: p[2]})
			}
			view, err := r.BeginObjectView(time.Now().UnixNano(), 1280, 720)
			if err != nil {
				t.Fatal(err)
			}
			if len(setup.Boxes) != 1 {
				t.Fatalf("%d detector matches", len(setup.Boxes))
			}
			if i == 3 {
				if _, err := r.LocateObjectView(view, setup.Boxes[0]); err == nil {
					t.Fatal("background-contaminated range authorized approach")
				}
			}
			target := view.RecordedTarget(setup.Boxes[0])
			if target.CapturedAt.IsZero() {
				t.Fatal("no recorded position")
			}
			// Distance to the nearest face of the box footprint. Target is a point on its visible surface.
			dx := math.Abs(target.X-setup.Center[0]) - setup.Half[0]
			dy := math.Abs(-target.Z-setup.Center[1]) - setup.Half[1]
			surfaceError := math.Abs(math.Hypot(max(dx, 0), max(dy, 0)) + min(max(dx, dy), 0))
			if surfaceError > .12 {
				t.Errorf("surface error %.3f m at (%.3f,%.3f)", surfaceError, target.X, target.Z)
			}
			t.Logf("target (%.3f, %.3f), surface error %.3f m, %d supporting returns", target.X, target.Z, surfaceError, target.Support)
		})
	}
}
