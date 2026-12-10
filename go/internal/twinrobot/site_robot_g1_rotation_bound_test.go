package twinrobot

import (
	"math"
	"math/rand"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func TestG1BodyRotationPaddingContainsEveryCorner(t *testing.T) {
	random := rand.New(rand.NewSource(42))
	for i := 0; i < 10000; i++ {
		body := sitenav.BodyEnvelope{HalfLength: .35 + 1.65*random.Float64(), HalfWidth: .155 + 1.845*random.Float64(), Height: 1.4}
		theta := 2 * math.Pi * random.Float64()
		if i < 5 {
			theta = []float64{0, 1e-14, .53, math.Pi / 2, 2 * math.Pi}[i]
		}
		a, b := body.HalfLength+sitenav.Clearance, body.HalfWidth+sitenav.Clearance
		padding := g1BodyRotationPadding(body, theta)
		if padding < 0 || padding > math.Hypot(a, b)*math.Min(theta, 2)+1e-14 {
			t.Fatalf("padding escaped previous bound: body%+v theta%v pad%v", body, theta, padding)
		}
		angles := []float64{0, theta, -theta, (2*random.Float64() - 1) * theta}
		for _, critical := range []float64{math.Atan2(b, a), math.Atan2(a, b)} {
			if critical <= theta {
				angles = append(angles, critical, -critical)
			}
		}
		for _, angle := range angles {
			s, c := math.Sincos(angle)
			for _, x := range []float64{-a, a} {
				for _, y := range []float64{-b, b} {
					if math.Abs(x*c-y*s) > a+padding+1e-12 || math.Abs(x*s+y*c) > b+padding+1e-12 {
						t.Fatalf("rotated corner escaped: body%+v theta%v angle%v pad%v", body, theta, angle, padding)
					}
				}
			}
		}
		if theta == 0 && padding != 0 {
			t.Fatal("stationary orientation gained padding")
		}
	}
}

func TestG1BodyRotationPaddingUsesInteriorExtrema(t *testing.T) {
	body := sitenav.BodyEnvelope{HalfLength: .55, HalfWidth: .25, Height: 1.4}
	want := math.Hypot(.55, .25) - .25
	for _, theta := range []float64{math.Atan2(.55, .25), math.Pi / 2, math.Pi, 4 * math.Pi} {
		if got := g1BodyRotationPadding(body, theta); math.Abs(got-want) > 2e-12 {
			t.Fatalf("missed interior maximum: theta%v got%v want%v", theta, got, want)
		}
	}
}

func measuredRotationGrid(t testing.TB, body sitenav.BodyEnvelope, extra ...sitenav.Vertex) sitenav.Grid {
	t.Helper()
	now := time.Now()
	o := sitenav.Observations{Body: body, Pose: sitenav.Pose{Height: .8, Captured: now, Received: now}}
	points := append(typedFloorPoints(), extra...)
	if err := o.ReceiveCloud(points, now, now, now, .05); err != nil || o.FloorFault != "" {
		t.Fatalf("measured body grid unavailable: %v %s", err, o.FloorFault)
	}
	return o.Grid
}

func TestG1BodyRotationKeepsMeasuredHazardsAndUnknownFloor(t *testing.T) {
	for _, body := range []sitenav.BodyEnvelope{
		{HalfLength: .35, HalfWidth: .35, Height: 1.4},
		{HalfLength: .55, HalfWidth: .25, Height: 1.4},
		{HalfLength: .35, HalfWidth: .65, Height: 1.4},
	} {
		for _, heading := range []float64{-math.Pi / 2, .37, math.Pi / 2} {
			for _, direction := range []float64{-1, 1} {
				const yawRate = .8
				theta := yawRate*.2 + yawRate*yawRate/2 + .05
				angle := heading + direction*theta
				s, c := math.Sincos(angle)
				for _, x := range []float64{-body.HalfLength, body.HalfLength} {
					for _, y := range []float64{-body.HalfWidth, body.HalfWidth} {
						point := sitenav.Point{X: x*c - y*s, Y: x*s + y*c}
						cell := sitenav.Cell{X: int(math.Floor(point.X / sitenav.CellSize)), Y: int(math.Floor(point.Y / sitenav.CellSize))}
						for _, hazard := range []string{"unknown", "occupied", "voxel"} {
							grid := measuredRotationGrid(t, body)
							if !g1TrackingClearance(grid, sitenav.Pose{Yaw: heading}, body, 0, 0, yawRate, 0, nil) {
								t.Fatal("unobstructed measured fixture failed")
							}
							switch hazard {
							case "unknown":
								delete(grid.Floor, cell)
							case "occupied":
								grid.Obstacles[cell] = true
							case "voxel":
								grid = measuredRotationGrid(t, body, sitenav.Vertex{X: point.X, Y: point.Y, Z: .15})
							}
							var evidence sitenav.ClearanceCells
							if g1TrackingClearance(grid, sitenav.Pose{Yaw: heading}, body, 0, 0, yawRate, 0, &evidence) {
								t.Fatalf("rotated body missed %s: body%+v heading%v direction%v point%+v", hazard, body, heading, direction, point)
							}
							if hazard == "unknown" && evidence.MissingFloor == nil || hazard != "unknown" && evidence.Occupied == nil {
								t.Fatal("hazard rejection lost measured evidence")
							}
						}
					}
				}
			}
		}
	}
}

var g1RotationPaddingBenchmarkSink float64

func BenchmarkG1BodyRotationPadding(b *testing.B) {
	body := sitenav.BodyEnvelope{HalfLength: .35, HalfWidth: .35, Height: 1.4}
	b.Run("prior-radius", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			theta := .05 + float64(i%49)*.01
			g1RotationPaddingBenchmarkSink = math.Hypot(body.HalfLength, body.HalfWidth) * math.Min(theta, 2)
		}
	})
	b.Run("rectangle", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			g1RotationPaddingBenchmarkSink = g1BodyRotationPadding(body, .05+float64(i%49)*.01)
		}
	})
}

func BenchmarkG1TrackingClearanceBodyRotation(b *testing.B) {
	body := sitenav.BodyEnvelope{HalfLength: .35, HalfWidth: .35, Height: 1.4}
	grid := measuredRotationGrid(b, body)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !g1TrackingClearance(grid, sitenav.Pose{}, body, .25, .1, .2, 0, nil) {
			b.Fatal("clear measured fixture failed")
		}
	}
}
