package displayregistration

import (
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	"math"
	"testing"
)

func TestAisleRequiresObservedStepAndCounterEnd(t *testing.T) {
	profile := Aisle{Heading: 0, WallSide: -.65, CupboardSide: -.25, CupboardStart: 1.9, CounterSide: .4, CounterEnd: 1.75}
	for _, trial := range []struct {
		name                            string
		cupboard, behindCounter, accept bool
	}{{"three faces and counter end", true, true, true}, {"two parallel walls", false, true, false}, {"empty space past counter", true, false, false}} {
		t.Run(trial.name, func(t *testing.T) {
			g := sitenav.VoxelMap{Origin: [3]float64{-3.2, -3.2, -.15}, Resolution: .05, Occupancy: make([]byte, 30*2048)}
			put := func(x, y, z float64) {
				ix := int(math.Round((x - g.Origin[0]) / g.Resolution))
				iy := int(math.Round((y - g.Origin[1]) / g.Resolution))
				iz := int(math.Round((z - g.Origin[2]) / g.Resolution))
				g.Occupancy[iz*2048+iy*16+ix/8] |= 128 >> uint(ix%8)
			}
			for i := -5; i <= 5; i++ {
				for j := -5; j <= 5; j++ {
					put(.05*float64(i), .05*float64(j), 0)
				}
			}
			for i := 0; i <= 58; i++ {
				x := .05 * float64(i)
				for iz := 4; iz <= 18; iz++ {
					z := float64(iz) * .05
					v := profile.WallSide
					if x >= profile.CupboardStart && trial.cupboard {
						v = profile.CupboardSide
					}
					put(x, -v, z)
					if x < profile.CounterEnd {
						put(x, -profile.CounterSide, z)
					} else if trial.behindCounter {
						put(x, -1, z)
					}
				}
			}
			fit, accepted := Register(g, sitenav.Point{}, 0, profile)
			if accepted != trial.accept || accepted && (math.Hypot(fit.Position.X, fit.Position.Y) > .20 || math.Abs(fit.Heading) > .12) {
				t.Fatalf("accepted=%v fit=%+v", accepted, fit)
			}
		})
	}
}
