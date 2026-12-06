package twinrobot

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/chairsurvey"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// Frozen MuJoCo returns (world XYZ in millimetres), Qwen3-VL 4B boxes,
// and Grounding DINO Tiny proposals from revision a2bb814d, before SAM
// (xyxy in thousandths) from six 1280x720 exposures per layout. The position
// oracle is the center of each chair; inference only gets image boxes and rays.
func TestChairSurveyRenderedLayouts(t *testing.T) {
	file, err := os.Open("testdata/chair-surveys.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var layouts []struct {
		Truth  [][2]float64
		Frames []struct {
			Yaw   float64
			Boxes [][4]float64
			Dino  []struct {
				Score float64
				Box   [4]float64
			}
			Points [][3]int
		}
	}
	if err := json.NewDecoder(reader).Decode(&layouts); err != nil {
		t.Fatal(err)
	}
	if len(layouts) != 10 {
		t.Fatal("missing survey layouts")
	}
	for _, detector := range []string{"qwen", "dino-0.25", "dino-0.50"} {
		exact, lower, wrong := 0, 0, 0
		for i, layout := range layouts {
			t.Run(fmt.Sprintf("%s/layout-%02d", detector, i+1), func(t *testing.T) {
				r, _ := readySiteRobot()
				owner, err := r.BeginLocalizationSearch(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer owner.Close()
				var survey chairsurvey.Survey
				start := time.Now().Add(-10 * time.Millisecond)
				for heading, f := range layout.Frames {
					now := start.Add(time.Duration(heading) * time.Millisecond)
					r.observed.Pose = sitenav.Pose{Height: .34, Yaw: f.Yaw, Captured: now, Received: now}
					r.observed.CloudAt = now
					var cloud []sitenav.Vertex
					for _, p := range f.Points {
						cloud = append(cloud, sitenav.Vertex{X: float64(p[0]) / 1000, Y: float64(p[1]) / 1000, Z: float64(p[2]) / 1000})
					}
					r.observed.Surfaces.Rejected = cloud
					view, err := owner.SearchCameraView(now.UnixNano(), now.Add(-time.Millisecond))
					if err != nil {
						t.Fatal(err)
					}
					var boxes [][4]float64
					proposals := f.Boxes
					if detector != "qwen" {
						proposals = nil
						for _, candidate := range f.Dino {
							if detector == "dino-0.25" || candidate.Score >= .5 {
								proposals = append(proposals, candidate.Box)
							}
						}
					}
					for _, b := range proposals {
						boxes = append(boxes, [4]float64{b[0] / 1000, b[1] / 1000, (b[2] - b[0]) / 1000, (b[3] - b[1]) / 1000})
					}
					measured, err := owner.MeasureSurveyView(view, boxes)
					if err != nil {
						t.Fatal(err)
					}
					survey.Observe(measured)
				}
				got := survey.Result("chair")
				if len(layout.Frames) != 6 {
					t.Fatal("missing survey headings")
				}
				if !got.Resolved {
					lower++
					if detector == "qwen" || got.Visible > len(layout.Truth) || len(got.Positions) != 0 {
						t.Fatalf("unexpected lower bound %+v for %d chairs", got, len(layout.Truth))
					}
					return
				}
				if got.Visible != len(layout.Truth) || len(got.Positions) != got.Visible {
					wrong++
					t.Fatalf("truth %v, survey %+v", layout.Truth, got)
				}
				exact++
				matched := make(map[int]bool)
				for _, p := range got.Positions {
					best, distance := -1, math.Inf(1)
					for id, c := range layout.Truth {
						d := math.Hypot(p.X-c[0], p.Z-c[1])
						if d < distance {
							best, distance = id, d
						}
					}
					// A surface point must lie within the seat footprint.
					if distance > .33 || matched[best] {
						t.Fatalf("chair %d at %v: distance %.2f, already matched %v", best, p, distance, matched[best])
					}
					matched[best] = true
				}
			})
		}
		if detector == "dino-0.50" && exact < 9 {
			t.Errorf("only %d of ten layouts still resolve at detector threshold 0.50", exact)
		}
		t.Logf("%s: %d correct exact counts, %d lower bounds, %d false exact counts", detector, exact, lower, wrong)
	}
}

func TestChairSurveyForegroundCannotBecomeAnApproach(t *testing.T) {
	r, view, box := objectFixture(t)
	view.samples = append(view.samples, sitenav.Vertex{X: 4, Z: .6})
	r.observed.Surfaces.Rejected = view.samples
	if _, err := r.LocateObjectView(view, box); err == nil {
		t.Fatal("survey background exception leaked into navigation")
	}
	p, _, err := projectBox(view.samples, view.pose, box, chairSurveySurface)
	if err != nil || math.Abs(p.X-2) > .01 {
		t.Fatal(p, err)
	}
	if _, _, err = projectBox([]sitenav.Vertex{{X: 2, Z: .4}, {X: 4, Z: .6}, {X: 4, Y: .1, Z: .7}}, view.pose, box, chairSurveySurface); err == nil {
		t.Fatal("accepted an unsupported foreground")
	}
}
