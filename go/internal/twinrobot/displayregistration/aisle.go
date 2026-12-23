// Package displayregistration estimates a map pose inside an operator-identified
// aisle. None of its evidence or outputs give a robot controller authority.
package displayregistration

import (
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	"math"
	"slices"
)

// Aisle describes measured scan surfaces. Heading points towards the cupboard
// step. Side coordinates increase to the right of that direction, and Start
// and End are the surfaces' coordinates along it, all in the room frame.
type Aisle struct {
	Heading       float64 `json:"heading_rad"`
	WallSide      float64 `json:"wall_side_m"`
	CupboardSide  float64 `json:"cupboard_side_m"`
	CupboardStart float64 `json:"cupboard_start_m"`
	CounterSide   float64 `json:"counter_side_m"`
	CounterEnd    float64 `json:"counter_end_m"`
}
type Fit struct {
	Position                                         sitenav.Point
	Heading, Rotation, Residual, AlternativeResidual float64
}

func (a Aisle) Valid() bool {
	for _, x := range []float64{a.Heading, a.WallSide, a.CupboardSide, a.CupboardStart, a.CounterSide, a.CounterEnd} {
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Abs(x) > 1000 {
			return false
		}
	}
	width, step := a.CounterSide-a.WallSide, a.CupboardSide-a.WallSide
	return width >= .5 && width <= 1.5 && step >= .18 && step <= .65 && step < width && math.Abs(a.CounterEnd-a.CupboardStart) <= .45
}

const bins = 29
const levels = 3
const step = .1
const firstBin = .125

type column struct {
	closest [3]float64
	count   int
}

func (c *column) add(d float64) {
	// The third-nearest return suppresses single isolated voxels.
	c.count++
	for i := range c.closest {
		if c.closest[i] == 0 || d < c.closest[i] {
			d, c.closest[i] = c.closest[i], d
			if d == 0 {
				return
			}
		}
	}
}

type face [levels][bins]column

func median(v []float64) float64 {
	slices.Sort(v)
	m := len(v) / 2
	if len(v)%2 == 1 {
		return v[m]
	}
	return .5 * (v[m-1] + v[m])
}

type observedFace struct {
	distance, spread float64
	values           []float64
}

func (f *face) window(low, high, sign float64) (observedFace, bool) {
	var values []float64
	bands := 0
	for j := range f {
		has := false
		for i := range f[j] {
			u := firstBin + float64(i)*step
			if u >= low && u <= high && f[j][i].count >= 3 {
				values = append(values, sign*f[j][i].closest[2])
				has = true
			}
		}
		if has {
			bands++
		}
	}
	if bands < 2 || len(values) < 5 {
		return observedFace{}, false
	}
	m := median(values)
	dev := make([]float64, len(values))
	for i, v := range values {
		dev[i] = math.Abs(v - m)
	}
	return observedFace{m, median(dev), values}, true
}

// A sloping view of a single unbroken plane can imitate a depth change in
// range bins. Both approaches to the putative corner must be parallel to the
// measured aisle over a substantial physical baseline.
func parallelFace(f *face, low, high float64) bool {
	var u, v, slopes []float64
	for i := 0; i < bins; i++ {
		x := firstBin + float64(i)*step
		if x < low || x > high {
			continue
		}
		var vals []float64
		for j := range f {
			c := f[j][i]
			if c.count >= 3 {
				vals = append(vals, c.closest[2])
			}
		}
		if len(vals) > 0 {
			u = append(u, x)
			v = append(v, median(vals))
		}
	}
	if len(u) < 5 || u[len(u)-1]-u[0] < .50 {
		return false
	}
	for i := range u {
		for j := i + 1; j < len(u); j++ {
			if u[j]-u[i] >= .35 {
				slopes = append(slopes, (v[j]-v[i])/(u[j]-u[i]))
			}
		}
	}
	return len(slopes) > 0 && math.Abs(median(slopes)) < .20
}

// transitionCost measures the change at the cupboard's leading edge. Face
// medians alone cannot distinguish several positions along a straight aisle.
func transitionCost(f *face, corner, outer, inner float64) (float64, bool) {
	before, after, wrong := 0, 0, 0
	mid := .5 * (outer + inner)
	for i := 0; i < bins; i++ {
		u := firstBin + float64(i)*step
		if math.Abs(u-corner) > .45 {
			continue
		}
		var values []float64
		for j := range f {
			col := f[j][i]
			if col.count >= 3 {
				values = append(values, -col.closest[2])
			}
		}
		if len(values) == 0 {
			continue
		}
		in := median(values) >= mid
		if u < corner {
			before++
			if in {
				wrong++
			}
		} else {
			after++
			if !in {
				wrong++
			}
		}
	}
	if before < 2 || after < 2 || wrong > 2 {
		return 0, false
	}
	return .18 * float64(wrong) / float64(before+after), true
}

func observedRightBeyond(f *face, start, end, near float64) int {
	n := 0
	for i := 0; i < bins; i++ {
		u := firstBin + float64(i)*step
		if u < start || u > end {
			continue
		}
		for level := 0; level < levels; level++ {
			g := f[level][i]
			if g.count >= 3 && g.closest[2] > near+.12 {
				n++
				break
			}
		}
	}
	return n
}

type feature struct {
	x, y  float64
	level int
}
type trial struct {
	Fit
	axis, corner float64
}

func observedFeatures(scan sitenav.VoxelMap, q sitenav.Point) []feature {
	if scan.Resolution < .02 || scan.Resolution > .1 || len(scan.Occupancy) == 0 || len(scan.Occupancy) > 2<<20 {
		return nil
	}
	var floors []float64
	// The floor must be measured near the physical robot, underneath its base.
	for p := range scan.Points {
		if math.Hypot(p.X-q.X, p.Y-q.Y) < .45 && p.Z < .10 && p.Z > -.25 {
			floors = append(floors, p.Z)
		}
	}
	if len(floors) < 8 {
		return nil
	}
	floor := median(floors)
	var out []feature
	for p := range scan.Points {
		x, y, z := p.X-q.X, p.Y-q.Y, p.Z-floor
		if x*x+y*y >= 3.15*3.15 || z < .19 || z >= .93 {
			continue
		}
		level := 0
		if z >= .55 {
			level = 2
		} else if z >= .35 {
			level = 1
		}
		out = append(out, feature{x, y, level})
	}
	return out
}
func searchDirection(pts []feature, theta, yaw float64, profile Aisle) []trial {
	sn, cs := math.Sincos(theta)
	var left, right face
	for _, p := range pts {
		u, v := p.x*cs+p.y*sn, p.x*sn-p.y*cs
		i := int(math.Floor((u-firstBin)/step + .5))
		if i < 0 || i >= bins || math.Abs(v) <= .15 || math.Abs(v) >= 1.5 {
			continue
		}
		if v < 0 {
			left[p.level][i].add(-v)
		} else {
			right[p.level][i].add(v)
		}
	}
	var out []trial
	fy, fx := math.Sincos(profile.Heading)
	for i := 0; i <= 21; i++ {
		corner := .45 + float64(i)*step
		before := math.Max(.05, corner-1.4)
		if !parallelFace(&left, before, corner-.12) || !parallelFace(&right, before, corner-.12) {
			continue
		}
		closeSide, ok := left.window(before, corner-.12, -1)
		if !ok {
			continue
		}
		cupboard, ok := left.window(corner+.08, corner+.55, -1)
		if !ok {
			continue
		}
		counter, ok := right.window(before, corner-.12, 1)
		if !ok {
			continue
		}
		width, depth := counter.distance-closeSide.distance, cupboard.distance-closeSide.distance
		if depth < .18 || depth > .65 || width < .55 || width > 1.38 {
			continue
		}
		// Count actual returns behind the end of the counter. Missing voxels do
		// not establish clearance or an end. The opposite side must step inward.
		counterEnd := corner + profile.CounterEnd - profile.CupboardStart
		if observedRightBeyond(&right, counterEnd+.22, counterEnd+1.01, counter.distance) < 2 {
			continue
		}
		v := (profile.WallSide - closeSide.distance + profile.CupboardSide - cupboard.distance + profile.CounterSide - counter.distance) / 3
		u := profile.CupboardStart - corner
		if v-profile.WallSide < .16 || profile.CounterSide-v < .16 {
			continue
		}
		sets := [3]observedFace{closeSide, cupboard, counter}
		targets := [3]float64{profile.WallSide, profile.CupboardSide, profile.CounterSide}
		cost := 0.
		for j, part := range sets {
			res := make([]float64, len(part.values))
			for k, x := range part.values {
				res[k] = math.Min(.5, math.Abs(x+v-targets[j]))
			}
			cost += median(res)/3 + .55*part.spread
		}
		edgeCost, bracketed := transitionCost(&left, corner, closeSide.distance, cupboard.distance)
		if !bracketed {
			continue
		}
		cost += .25*math.Abs(depth-(profile.CupboardSide-profile.WallSide)) + edgeCost
		rot := math.Remainder(profile.Heading-theta, 2*math.Pi)
		out = append(out, trial{Fit: Fit{Position: sitenav.Point{X: u*fx + v*fy, Y: u*fy - v*fx}, Heading: math.Remainder(yaw+rot, 2*math.Pi), Rotation: rot, Residual: cost}, axis: theta, corner: corner})
	}
	return out
}

// Register searches the full heading interval using three vertical slices of
// actual voxels. Its metric residual is the mismatch between three measured
// faces. It requires supporting evidence for both longitudinal changes and
// rejects comparable distinct fits within the operator-selected aisle.
func Register(scan sitenav.VoxelMap, q sitenav.Point, yaw float64, profile Aisle) (Fit, bool) {
	if !profile.Valid() || !q.Valid() || math.IsNaN(yaw) || math.IsInf(yaw, 0) {
		return Fit{}, false
	}
	pts := observedFeatures(scan, q)
	if len(pts) < 100 {
		return Fit{}, false
	}
	var trials []trial
	for i := 0; i < 180; i++ {
		trials = append(trials, searchDirection(pts, float64(i)*math.Pi/90, yaw, profile)...)
	}
	if len(trials) == 0 {
		return Fit{}, false
	}
	slices.SortFunc(trials, func(a, b trial) int {
		if a.Residual < b.Residual {
			return -1
		}
		if a.Residual > b.Residual {
			return 1
		}
		return 0
	})
	best := trials[0]
	if best.Residual > .19 {
		return Fit{}, false
	}

	for _, other := range trials[1:] {
		if math.Abs(other.corner-best.corner) > .40 || math.Abs(math.Remainder(other.axis-best.axis, 2*math.Pi)) > 15*math.Pi/180 {
			best.AlternativeResidual = other.Residual
			return best.Fit, other.Residual > best.Residual+.055
		}
	}
	return best.Fit, true
}
