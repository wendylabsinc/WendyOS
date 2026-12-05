// Package sitenav plans bounded Go2 journeys through observed floor cells.
// Ramp routes require continuous measured ground. Site alignment is
// session-local, manually placed or confirmed from scan-matching candidates.
package sitenav

import (
	"container/heap"
	"errors"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree/motionlimits"
)

const CellSize = 0.10

// No extra stand-off beyond the body envelope. Swept-body collision checks
// and velocity-dependent stopping distance still apply.
const Clearance = 0.0

// Standing envelope around the odometry base origin, using Unitree's
// 70 x 31 x 40 cm dimensions (https://www.unitree.com/go2/).
// Attachments extending outside this envelope require a larger footprint.
const HalfLength = 0.35
const HalfWidth = 0.155
const StandingHeight = 0.40
const MaxDistance = 8.0
const MaxRouteLength = 12.0

type Point struct{ X, Y float64 }
type Cell struct{ X, Y int }
type Grid struct {
	terrain          rampSurface
	Floor, Obstacles map[Cell]bool
	// Occupied voxels retain their measured footprint within the coarse grid.
	// A blocked cell without voxel detail is a drop or a full-cell obstacle.
	voxels            map[Cell][]obstacleVoxel
	returnHeights     map[obstacleVoxel]float64 // highest blocking return above local ground
	dropHeights       map[Cell]float64          // signed, where a lower surface was measured
	belowFloor        map[Cell]bool             // lower returns without level floor above them
	shortForwardLease bool
	stoppingRoom      bool
	floorHeight       float64
	// An adapter may enlarge the default body envelope, never shrink it.
	body BodyEnvelope
}

// BodyEnvelope describes the standing collision envelope in metres. Zero
// values retain the Go2 dimensions; adapters for larger robots must supply
// their complete swept standing envelope.
type BodyEnvelope struct {
	HalfLength float64 `json:"half_length"`
	HalfWidth  float64 `json:"half_width"`
	Height     float64 `json:"body_top"`
}

func (b BodyEnvelope) Valid() bool {
	return finite(b.HalfLength) && finite(b.HalfWidth) && finite(b.Height) &&
		b.HalfLength >= HalfLength && b.HalfLength <= 2 &&
		b.HalfWidth >= HalfWidth && b.HalfWidth <= 2 &&
		b.Height >= StandingHeight && b.Height <= 3
}

func (g Grid) halfExtents() (float64, float64) {
	return math.Max(HalfLength, g.body.HalfLength), math.Max(HalfWidth, g.body.HalfWidth)
}

// ObservedClearFloor returns measured cells only. Call on the original scan,
// never the departure grid that may contain an operator-authorized allowance.
func (g Grid) ObservedClearFloor() []Point {
	var points []Point
	for c, observed := range g.Floor {
		if observed && !g.Obstacles[c] {
			points = append(points, center(c))
		}
	}
	return points
}

func (g Grid) CheckLocalDestination(p Point, allowUnobserved bool) error {
	if !p.Valid() {
		return errors.New("Invalid destination.")
	}
	c := cell(p)
	if g.Obstacles[c] {
		return errors.New("An obstacle or drop blocks that destination.")
	}
	if !g.Floor[c] && (!allowUnobserved || g.HasRamp()) {
		return errors.New("Choose a destination on measured floor.")
	}
	return nil
}

// FloorRaster projects measured cells into a compact odometry-aligned image.
// Rows increase along odometry Y. Unknown, floor, obstacle and drop are 0..3.
func (g Grid) FloorRaster() (origin Point, width int, pixels []byte) {
	if len(g.Floor) == 0 {
		return
	}
	var lo, hi Cell
	for c := range g.Floor {
		lo, hi = c, c
		break
	}
	extend := func(c Cell) {
		lo.X, lo.Y = min(lo.X, c.X), min(lo.Y, c.Y)
		hi.X, hi.Y = max(hi.X, c.X), max(hi.Y, c.Y)
	}
	for c := range g.Floor {
		extend(c)
	}
	for c := range g.Obstacles {
		extend(c)
	}
	width, height := hi.X-lo.X+1, hi.Y-lo.Y+1
	// The navigation scan is clipped to a 10 m radius before classification.
	if width > 256 || height > 256 {
		return Point{}, 0, nil
	}
	pixels = make([]byte, width*height)
	index := func(c Cell) int { return (c.Y-lo.Y)*width + c.X - lo.X }
	for c, floor := range g.Floor {
		if floor {
			pixels[index(c)] = 1
		}
	}
	for c, blocked := range g.Obstacles {
		if blocked {
			pixels[index(c)] = 2
			if len(g.voxels[c]) == 0 {
				pixels[index(c)] = 3
			}
		}
	}
	return Point{float64(lo.X) * CellSize, float64(lo.Y) * CellSize}, width, pixels
}

type Departure struct {
	Position  Point
	Yaw       float64
	feet      [4]Vertex
	footCount int
	level     bool
	fringe    [4]solePatch

	SearchStart *StanceFloor `json:"-"` // fixed for the lifetime of an owned search
}

// The sole diameter is smaller than a grid cell, so it touches at most four.
type solePatch struct {
	cells [4]Cell
	count int
}

func (p *solePatch) members() []Cell { return p.cells[:p.count] }

// Departure snapshots the stance once. A loaded foot may occupy a cell just
// outside the nominal body rectangle. Never project support between the feet.
func (o *Observations) Departure(now time.Time) *Departure {
	p := o.Pose
	d := &Departure{Position: p.Position, Yaw: p.Yaw}
	s, c := math.Sincos(p.Yaw)
	for _, foot := range o.contacts.soles(p, o.FloorHeight, now) {
		dx, dy := foot.X-p.Position.X, foot.Y-p.Position.Y
		if math.Abs(dx*c+dy*s) <= HalfLength+CellSize && math.Abs(-dx*s+dy*c) <= HalfWidth+CellSize {
			d.feet[d.footCount] = foot
			d.footCount++
		}
	}
	// A neighboring cell needs a level standing body as well as planted feet.
	d.level = d.footCount >= 3 && math.Cos(p.Roll)*math.Cos(p.Pitch) >= math.Cos(10*math.Pi/180)
	if d.level {
		d.fringe = o.Grid.departureFootCells(d, o.Grid.departureBody(d))
	}
	return d
}

// A supervised, fixed departure footprint, never a moving bubble of free space.
// Allow missing floor beneath the body, beside a loaded foot, or within the
// search's fixed starting area. Check hazards against the live scan.
func (g Grid) WithDeparture(d *Departure) Grid {
	if g.terrain != nil || d == nil || !d.Position.Valid() || !finite(d.Yaw) {
		return g
	}
	floor := make(map[Cell]bool, len(g.Floor)+100)
	for c, v := range g.Floor {
		floor[c] = v
	}
	body := g.departureBody(d)
	for c := range body {
		if d.SearchStart == nil || !g.belowFloor[c] {
			floor[c] = true
		}
	}
	g.applyStanceFloor(floor, d.SearchStart)
	for i, patch := range g.departureFootCells(d, body) {
		foot := d.feet[i]
		contact := cell(Point{foot.X, foot.Y})
		for _, c := range patch.members() {
			if c == contact || slices.Contains(d.fringe[i].members(), c) {
				floor[c] = true
			}
		}
	}
	g.Floor = floor
	return g
}

func (g Grid) departureBody(d *Departure) map[Cell]bool {
	body := make(map[Cell]bool)
	g.sweptCells(d.Position, d.Position, d.Yaw, 0, func(c Cell) bool {
		body[c] = true
		return true
	})
	return body
}

func (g Grid) departureFootCells(d *Departure, body map[Cell]bool) [4]solePatch {
	supported, count, level := g.supportedFeet(d)
	// A direct sole contact retains its original allowance. Its surrounding
	// cells need at least three loaded feet standing at the same floor level.
	fringe := level && count >= 3
	var allowances [4]solePatch
	for i, foot := range d.feet[:d.footCount] {
		if supported[i] {
			allowances[i] = g.departureSoleCells(foot, body, fringe)
			if allowances[i].count == 0 {
				if c, ok := g.departureFootCell(foot, body, fringe); ok {
					allowances[i] = solePatch{cells: [4]Cell{c}, count: 1}
				}
			}
		}
	}
	return allowances
}

func (g Grid) supportedFeet(d *Departure) ([4]bool, int, bool) {
	var supported [4]bool
	count := 0
	low, high := math.Inf(1), math.Inf(-1)
	for i, foot := range d.feet[:d.footCount] {
		c := cell(Point{foot.X, foot.Y})
		if math.Abs(foot.Z-g.floorHeight) <= .06 && !g.Obstacles[c] && !g.belowFloor[c] {
			supported[i] = true
			count++
			low, high = math.Min(low, foot.Z), math.Max(high, foot.Z)
		}
	}
	return supported, count, d.level && high-low <= .06
}

// A single sole may cross a cell edge or corner. Treat the missing cells
// touched by its 22 mm radius as one patch when the raw scan encloses it.
func (g Grid) departureSoleCells(foot Vertex, body map[Cell]bool, stable bool) solePatch {
	if !stable {
		return solePatch{}
	}
	lo := cell(Point{foot.X - go2SoleRadius, foot.Y - go2SoleRadius})
	hi := cell(Point{foot.X + go2SoleRadius, foot.Y + go2SoleRadius})
	var patch solePatch
	for y := lo.Y; y <= hi.Y; y++ {
		for x := lo.X; x <= hi.X; x++ {
			c := Cell{x, y}
			if !body[c] && !g.Floor[c] && distanceToFootCell(foot, c) < go2SoleRadius {
				patch.cells[patch.count] = c
				patch.count++
			}
		}
	}
	if patch.count < 2 {
		return solePatch{}
	}
	for _, c := range patch.members() {
		if !g.enclosedAtDeparture(c, body, false, patch.members()) {
			return solePatch{}
		}
	}
	if !g.enclosedFloorShadow(patch.cells[0], body) {
		return solePatch{}
	}
	return patch
}

func distanceToFootCell(foot Vertex, c Cell) float64 {
	p := center(c)
	dx := math.Max(0, math.Abs(foot.X-p.X)-CellSize/2)
	dy := math.Max(0, math.Abs(foot.Y-p.Y)-CellSize/2)
	return math.Hypot(dx, dy)
}

// Prefer direct contact. Bridge at most one unambiguous cell per foot and
// measure the distance to its closest point from the collision sphere.
func (g Grid) departureFootCell(foot Vertex, body map[Cell]bool, fringe bool) (Cell, bool) {
	contact := cell(Point{foot.X, foot.Y})
	const reach = CellSize + go2SoleRadius
	lo, hi := contact, contact
	if fringe {
		lo = cell(Point{foot.X - reach, foot.Y - reach})
		hi = cell(Point{foot.X + reach, foot.Y + reach})
	}
	var candidate Cell
	count := 0
	for y := lo.Y; y <= hi.Y; y++ {
		for x := lo.X; x <= hi.X; x++ {
			c := Cell{x, y}
			if g.Floor[c] || body[c] || g.Obstacles[c] || g.belowFloor[c] {
				continue
			}
			if distanceToFootCell(foot, c) > reach || !g.enclosedAtDeparture(c, body, c == contact, nil) {
				continue
			}
			if c == contact {
				return c, true
			}
			if g.enclosedFloorShadow(c, body) {
				candidate = c
				count++
			}
		}
	}
	return candidate, count == 1
}

// Check the complete collar against this scan and the original body. Newly
// permitted cells from a different sole cannot enclose this patch.
func (g Grid) enclosedAtDeparture(c Cell, body map[Cell]bool, directContact bool, patch []Cell) bool {
	besideBody := false
	for y := c.Y - 1; y <= c.Y+1; y++ {
		for x := c.X - 1; x <= c.X+1; x++ {
			n := Cell{x, y}
			if n == c {
				continue
			}
			if g.Obstacles[n] || g.belowFloor[n] || !body[n] && !g.Floor[n] && !slices.Contains(patch, n) {
				return false
			}
			besideBody = besideBody || body[n]
		}
	}
	return directContact || besideBody
}

// Follow missing raw floor beneath the body as well. A measured collar at
// one foot must not hide a ledge reaching the far side of the standing body.
func (g Grid) enclosedFloorShadow(start Cell, body map[Cell]bool) bool {
	seen := map[Cell]bool{start: true}
	queue := []Cell{start}
	for i := 0; i < len(queue); i++ {
		c := queue[i]
		besideBody := false
		for y := c.Y - 1; y <= c.Y+1; y++ {
			for x := c.X - 1; x <= c.X+1; x++ {
				n := Cell{x, y}
				besideBody = besideBody || body[n]
				if g.Obstacles[n] || g.belowFloor[n] {
					return false
				}
				if !g.Floor[n] && !seen[n] {
					seen[n] = true
					queue = append(queue, n)
				}
			}
		}
		if !besideBody {
			return false
		}
	}
	return true
}

// WithUnobservedFloor is an explicit supervised traversal policy. It admits
// missing floor within the bounded planning area, but never removes occupied
// cells or measured drops. It must not be used as localization evidence.
func (g Grid) WithUnobservedFloor(origin Point) Grid {
	return g.WithUnobservedFloorWithin(origin, MaxDistance+1) // goal plus braking room
}

// WithUnobservedFloorWithin bounds the planning copy to the motion being checked.
func (g Grid) WithUnobservedFloorWithin(origin Point, radius float64) Grid {
	if g.terrain != nil || !origin.Valid() {
		return g
	}
	floor := make(map[Cell]bool, len(g.Floor))
	for c, v := range g.Floor {
		floor[c] = v
	}
	lo, hi := cell(Point{origin.X - radius, origin.Y - radius}), cell(Point{origin.X + radius, origin.Y + radius})
	for y := lo.Y; y <= hi.Y; y++ {
		for x := lo.X; x <= hi.X; x++ {
			floor[Cell{x, y}] = true
		}
	}
	g.Floor = floor
	return g
}

func (g Grid) ClearanceError(p Point, subject string) error {
	return g.PoseClearanceError(p, 0, subject)
}

func (g Grid) PoseClearanceError(p Point, yaw float64, subject string) error {
	if !p.Valid() || !finite(yaw) {
		return errors.New("Invalid map pose.")
	}
	missing, blocked := false, false
	var evidence ClearanceCells
	g.sweptCells(p, p, yaw, 0, func(c Cell) bool {
		blocked = blocked || g.obstacleOverlaps(c, p, p, yaw, 0, &evidence, nil)
		missing = missing || !g.Floor[c]
		return true
	})
	if blocked {
		return errors.New("An obstacle or drop overlaps Go2's footprint at " + subject + "." + evidence.HeightMessage())
	}
	if missing {
		return errors.New("LiDAR has not observed all the floor beneath Go2's footprint at " + subject + ".")
	}
	return nil
}

// sweptCells tests whole occupied cells against the exact convex sweep of an
// oriented rectangle. Separating axes include both rectangle and grid axes,
// plus the sweep edge. Checking only cell centers misses thin corner overlaps.
func (g Grid) sweptCells(a, b Point, yaw, padding float64, visit func(Cell) bool) bool {
	if !a.Valid() || !b.Valid() || !finite(yaw) {
		return false
	}
	s, c := math.Sincos(yaw)
	l, w := g.halfExtents()
	l, w = l+Clearance+padding, w+Clearance+padding
	rx, ry := math.Abs(c)*l+math.Abs(s)*w, math.Abs(s)*l+math.Abs(c)*w
	lo := cell(Point{math.Min(a.X, b.X) - rx, math.Min(a.Y, b.Y) - ry})
	hi := cell(Point{math.Max(a.X, b.X) + rx, math.Max(a.Y, b.Y) + ry})
	axes := []Point{{1, 0}, {0, 1}, {c, s}, {-s, c}}
	if d := a.Distance(b); d > 1e-9 {
		axes = append(axes, Point{-(b.Y - a.Y) / d, (b.X - a.X) / d})
	}
	type projection struct {
		axis   Point
		lo, hi float64
	}
	spans := make([]projection, 0, len(axes))
	for _, axis := range axes {
		radius := l*math.Abs(axis.X*c+axis.Y*s) + w*math.Abs(-axis.X*s+axis.Y*c)
		radius += CellSize / 2 * (math.Abs(axis.X) + math.Abs(axis.Y))
		pa, pb := a.X*axis.X+a.Y*axis.Y, b.X*axis.X+b.Y*axis.Y
		spans = append(spans, projection{axis, math.Min(pa, pb) - radius, math.Max(pa, pb) + radius})
	}
	for y := lo.Y; y <= hi.Y; y++ {
		for x := lo.X; x <= hi.X; x++ {
			q := Cell{x, y}
			p := center(q)
			overlap := true
			for _, span := range spans {
				v := p.X*span.axis.X + p.Y*span.axis.Y
				if v <= span.lo+1e-9 || v >= span.hi-1e-9 {
					overlap = false
					break
				}
			}
			if overlap && !visit(q) {
				return false
			}
		}
	}
	return true
}

func (g Grid) ClearPose(p Point, yaw float64) bool {
	return g.Sweep(p, p, yaw)
}

func (g Grid) Sweep(a, b Point, yaw float64) bool {
	return g.SweepWithMargin(a, b, yaw, 0)
}

// SweepWithMargin reserves additional clearance around a straight movement.
func (g Grid) SweepWithMargin(a, b Point, yaw, margin float64) bool {
	if !finite(margin) || margin < 0 || margin > 1 {
		return false
	}
	return g.sweptCells(a, b, yaw, margin, func(c Cell) bool { return g.Floor[c] && !g.obstacleOverlaps(c, a, b, yaw, margin, nil, nil) })
}

// CheckTranslation checks obstacles throughout the padded sweep. A straight
// forward leg can restrict required floor observations to the area its body
// can reach. The predicate receives the center of each missing floor cell.
func (g Grid) CheckTranslation(a, b Point, yaw, margin float64, requiresFloor func(Point) bool) (clear bool, gap *Point) {
	return g.CheckTranslationCells(a, b, yaw, margin, requiresFloor, nil)
}

func (g Grid) CheckTranslationCells(a, b Point, yaw, margin float64, requiresFloor func(Point) bool, evidence *ClearanceCells) (clear bool, gap *Point) {
	return g.checkTranslationCells(a, b, yaw, margin, requiresFloor, evidence, nil)
}

// CheckEscapeTranslation keeps the full floor and obstacle sweep except for
// raised departure returns whose initial separation is maintained.
func (g Grid) CheckEscapeTranslation(a, b Point, yaw, margin float64, evidence *ClearanceCells, departure *TranslationDeparture) (bool, *Point) {
	return g.checkTranslationCells(a, b, yaw, margin, nil, evidence, departure)
}

func (g Grid) checkTranslationCells(a, b Point, yaw, margin float64, requiresFloor func(Point) bool, evidence *ClearanceCells, departure *TranslationDeparture) (clear bool, gap *Point) {
	if !finite(margin) || margin < 0 || margin > 1 {
		return false, nil
	}
	blocked := false
	distance := math.Inf(1)
	valid := g.sweptCells(a, b, yaw, margin, func(c Cell) bool {
		if !blocked && g.obstacleOverlaps(c, a, b, yaw, margin, evidence, departure) {
			blocked = true
		}
		if !g.Floor[c] {
			p := center(c)
			if (requiresFloor == nil || requiresFloor(p)) && a.Distance(p) < distance {
				distance = a.Distance(p)
				gap = &p
				if evidence != nil {
					evidence.MissingFloor = &c
				}
			}
		}
		return true
	})
	return valid && !blocked && gap == nil, gap
}

// NearestMissingFloorInSweep reports the closest missing floor cell in the full sweep.
func (g Grid) NearestMissingFloorInSweep(a, b Point, yaw, margin float64) (Point, bool) {
	_, gap := g.CheckTranslation(a, b, yaw, margin, nil)
	if gap == nil {
		return Point{}, false
	}
	return *gap, true
}

// Turn checks the shortest in-place turn used by the controller. Padding bounds
// every corner's travel between angular samples, so intermediate poses cannot
// slip between the checks. Translation and rotation are commanded separately.
func (g Grid) Turn(p Point, from, to float64) bool {
	return g.TurnWithMargin(p, from, to, 0)
}

// TurnWithMargin reserves a bounded drift allowance throughout the turn.
func (g Grid) TurnWithMargin(p Point, from, to, margin float64) bool {
	return g.CheckTurnCells(p, from, to, margin, nil)
}

func (g Grid) CheckTurnCells(p Point, from, to, margin float64, evidence *ClearanceCells) bool {
	if !finite(margin) || margin < 0 || margin > 1 {
		return false
	}
	return g.turnCellsAtMargin(p, from, to, margin, func(c Cell, yaw, padding float64) bool {
		floor := g.Floor[c]
		occupied := g.obstacleOverlaps(c, p, p, yaw, padding, evidence, nil)
		if evidence != nil && !floor {
			evidence.MissingFloor = &c
		}
		return floor && !occupied
	})
}

func (g Grid) turnCells(p Point, from, to float64, visit func(Cell) bool) bool {
	return g.turnCellsAt(p, from, to, func(c Cell, _, _ float64) bool { return visit(c) })
}

func (g Grid) turnCellsAt(p Point, from, to float64, visit func(Cell, float64, float64) bool) bool {
	return g.turnCellsAtMargin(p, from, to, 0, visit)
}

func (g Grid) turnCellsAtMargin(p Point, from, to, margin float64, visit func(Cell, float64, float64) bool) bool {
	if !finite(from) || !finite(to) {
		return false
	}
	delta := math.Remainder(to-from, 2*math.Pi)
	n := max(1, int(math.Ceil(math.Abs(delta)/(math.Pi/90))))
	l, w := g.halfExtents()
	padding := margin + math.Hypot(l+Clearance+margin, w+Clearance+margin)*math.Abs(delta)/float64(n)/2
	for i := 0; i <= n; i++ {
		yaw := from + delta*float64(i)/float64(n)
		if !g.sweptCells(p, p, yaw, padding, func(c Cell) bool { return visit(c, yaw, padding) }) {
			return false
		}
	}
	return true
}

func Heading(a, b Point) float64 { return math.Atan2(b.Y-a.Y, b.X-a.X) }

// RayHit returns the distance from origin to the first measured obstacle cell
// along heading, sampled between from and to metres. It reads LiDAR evidence
// for ranging a seen object; it never authorizes movement.
func (g Grid) RayHit(origin Point, heading, from, to float64) (float64, bool) {
	if !origin.Valid() || !finite(heading) {
		return 0, false
	}
	for d := from; d <= to; d += CellSize / 2 {
		if g.Obstacles[cell(Point{origin.X + d*math.Cos(heading), origin.Y + d*math.Sin(heading)})] {
			return d, true
		}
	}
	return 0, false
}

func (g Grid) Transition(a Point, yaw float64, b Point) bool {
	if a.Distance(b) < 1e-9 {
		return g.ClearPose(a, yaw)
	}
	heading := Heading(a, b)
	return g.planningTurn(a, yaw, heading) && g.planningSweep(a, b, heading)
}

// Detours must leave room for the same command lease and braking checks as the
// controller. Otherwise a shortest path can graze an obstacle and stop again
// at its first bend. Ordinary footprint inspection still uses the raw grid.
func (g Grid) PlanDetour(start Point, yaw float64, goal Point) ([]Point, error) {
	g.stoppingRoom = true
	return g.PlanPose(start, yaw, goal)
}

func (g Grid) planningTurn(p Point, from, to float64) bool {
	if !g.Turn(p, from, to) {
		return false
	}
	if !g.stoppingRoom {
		return true
	}
	// Either correction direction can be needed as odometry approaches a bend.
	return g.Turn(p, to, to+TurnStoppingAngle) && g.Turn(p, to, to-TurnStoppingAngle)
}

// StoppingDistance covers the command lease, braking at 0.5 m/s² and 5 cm
// tracking error. Only pure forward commands can use the shorter gateway lease.
func (g Grid) StoppingDistance(forward, lateral float64) float64 {
	lease := motionlimits.MoveLease
	if g.shortForwardLease && forward > 0 && lateral == 0 {
		lease = motionlimits.ShortForwardLease
	}
	speed := math.Hypot(forward, lateral)
	return speed*lease.Seconds() + speed*speed + .05
}

func (g Grid) stoppingEnd(a, b Point) Point {
	if !g.stoppingRoom {
		return b
	}
	heading := Heading(a, b)
	distance := g.StoppingDistance(WalkingSpeed, 0)
	return Point{b.X + math.Cos(heading)*distance, b.Y + math.Sin(heading)*distance}
}

func (g Grid) planningSweep(a, b Point, heading float64) bool {
	if !g.stoppingRoom {
		return g.Sweep(a, b, heading)
	}
	end := g.stoppingEnd(a, b)
	return g.stoppingSweeps(heading, func(yaw, padding float64) bool {
		return g.sweptCells(a, end, yaw, padding, func(c Cell) bool {
			return g.Floor[c] && !g.obstacleOverlaps(c, a, end, yaw, padding, nil, nil)
		})
	})
}

// Small heading corrections can happen anywhere along a leg, not just at a
// waypoint. Reserve their turning stop envelope plus the tracking tolerance.
func (g Grid) stoppingSweeps(heading float64, visit func(float64, float64) bool) bool {
	steps := int(math.Ceil(2 * TurnStoppingAngle / (math.Pi / 90)))
	l, w := g.halfExtents()
	padding := .05 + math.Hypot(l+Clearance, w+Clearance)*TurnStoppingAngle/float64(steps)
	for i := 0; i <= steps; i++ {
		if !visit(heading-TurnStoppingAngle+2*TurnStoppingAngle*float64(i)/float64(steps), padding) {
			return false
		}
	}
	return true
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
func (p Point) Valid() bool {
	return finite(p.X) && finite(p.Y) && math.Abs(p.X) < 10000 && math.Abs(p.Y) < 10000
}
func (p Point) Distance(q Point) float64 { return math.Hypot(p.X-q.X, p.Y-q.Y) }
func cell(p Point) Cell {
	return Cell{int(math.Floor(p.X / CellSize)), int(math.Floor(p.Y / CellSize))}
}
func center(c Cell) Point {
	return Point{(float64(c.X) + 0.5) * CellSize, (float64(c.Y) + 0.5) * CellSize}
}

func (g Grid) Clear(p Point) bool      { return g.ClearPose(p, 0) }
func (g Grid) Segment(a, b Point) bool { return g.Sweep(a, b, Heading(a, b)) }

type routeState struct {
	cell    Cell
	heading int
}
type entry struct {
	state routeState
	score float64
}
type frontier []entry

func (h frontier) Len() int           { return len(h) }
func (h frontier) Less(i, j int) bool { return h[i].score < h[j].score }
func (h frontier) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *frontier) Push(v any)        { *h = append(*h, v.(entry)) }
func (h *frontier) Pop() any          { v := (*h)[len(*h)-1]; *h = (*h)[:len(*h)-1]; return v }

func (g Grid) Plan(start, goal Point) ([]Point, error) { return g.PlanPose(start, 0, goal) }

// Heading belongs to the search state: reaching a cell lengthways does not
// imply that Go2 can turn sideways there. The root keeps the actual unsnapped
// pose, and the final edge reaches the exact requested destination.
func (g Grid) PlanPose(start Point, yaw float64, goal Point) ([]Point, error) {
	deadline := time.Now().Add(2 * time.Second)
	path, err := g.planPose(start, yaw, goal, deadline)
	if err == nil || !start.Valid() || !goal.Valid() || !finite(yaw) || start.Distance(goal) > MaxDistance ||
		!g.ClearPose(start, yaw) || !g.Floor[cell(goal)] || g.Obstacles[cell(goal)] {
		return path, err
	}
	// The eight map headings can all require an impossible initial turn even
	// when the robot can leave a narrow space along its actual heading. Try
	// bounded straight prefixes before joining the same heading-aware search.
	// Keep the original grid/allowance and a single deadline for every attempt.
	for step := 1; step <= 8 && time.Now().Before(deadline); step++ {
		distance := float64(step) * CellSize
		exit := Point{start.X + distance*math.Cos(yaw), start.Y + distance*math.Sin(yaw)}
		if !g.planningSweep(start, exit, yaw) {
			break
		}
		tail, tailErr := g.planPose(exit, yaw, goal, deadline)
		if tailErr != nil {
			continue
		}
		length := distance
		for i := 1; i < len(tail); i++ {
			length += tail[i-1].Distance(tail[i])
		}
		if length <= MaxRouteLength {
			return append([]Point{start}, tail...), nil
		}
	}
	return nil, err
}

func (g Grid) planPose(start Point, yaw float64, goal Point, deadline time.Time) ([]Point, error) {
	if !start.Valid() || !goal.Valid() || !finite(yaw) || start.Distance(goal) > MaxDistance {
		return nil, errors.New("Choose a destination within 8 metres of Go2.")
	}
	if err := g.PoseClearanceError(start, yaw, "Go2"); err != nil {
		return nil, err
	}
	if g.Transition(start, yaw, goal) {
		return []Point{start, goal}, nil
	}
	if !g.Floor[cell(goal)] || g.Obstacles[cell(goal)] {
		return nil, errors.New("The destination needs clear floor for Go2's footprint.")
	}
	root := routeState{cell(start), 8}
	point := func(s routeState) Point {
		if s == root {
			return start
		}
		return Point{start.X + float64(s.cell.X-root.cell.X)*CellSize, start.Y + float64(s.cell.Y-root.cell.Y)*CellSize}
	}
	angle := func(s routeState) float64 {
		if s == root {
			return yaw
		}
		return float64(s.heading) * math.Pi / 4
	}
	open := &frontier{{root, 0}}
	heap.Init(open)
	cost := map[routeState]float64{root: 0}
	parents := map[routeState]routeState{}
	closed := map[routeState]bool{}
	directions := []Cell{{1, 0}, {1, 1}, {0, 1}, {-1, 1}, {-1, 0}, {-1, -1}, {0, -1}, {1, -1}}
	// Every node shares the start's sub-cell offset. Cache the swept cells
	// for each arrival/departure heading pair; translating that exact mask is
	// equivalent to repeating all geometric checks at every search node.
	masks := map[[2]int][]Cell{}
	transition := func(at routeState, to int, d Cell) bool {
		key := [2]int{at.heading, to}
		mask, ok := masks[key]
		if !ok {
			cells := map[Cell]bool{}
			collect := func(c Cell) bool { cells[Cell{c.X - root.cell.X, c.Y - root.cell.Y}] = true; return true }
			targetYaw := float64(to) * math.Pi / 4
			g.turnCells(start, angle(at), targetYaw, collect)
			if g.stoppingRoom {
				g.turnCells(start, targetYaw, targetYaw+TurnStoppingAngle, collect)
				g.turnCells(start, targetYaw, targetYaw-TurnStoppingAngle, collect)
			}
			end := Point{start.X + float64(d.X)*CellSize, start.Y + float64(d.Y)*CellSize}
			if g.stoppingRoom {
				end = g.stoppingEnd(start, end)
				g.stoppingSweeps(targetYaw, func(yaw, padding float64) bool {
					return g.sweptCells(start, end, yaw, padding, collect)
				})
			} else {
				g.sweptCells(start, end, targetYaw, 0, collect)
			}
			for c := range cells {
				mask = append(mask, c)
			}
			sort.Slice(mask, func(i, j int) bool {
				if mask[i].Y != mask[j].Y {
					return mask[i].Y < mask[j].Y
				}
				return mask[i].X < mask[j].X
			})
			masks[key] = mask
		}
		refine := false
		for _, offset := range mask {
			c := Cell{at.cell.X + offset.X, at.cell.Y + offset.Y}
			if !g.Floor[c] || (g.Obstacles[c] && len(g.voxels[c]) == 0) {
				return false
			}
			refine = refine || g.Obstacles[c]
		}
		if refine {
			a := point(at)
			return g.Transition(a, angle(at), Point{a.X + float64(d.X)*CellSize, a.Y + float64(d.Y)*CellSize})
		}
		return true
	}
	for open.Len() > 0 && len(closed) < 30000 {
		if len(closed)%128 == 0 && time.Now().After(deadline) {
			break
		}
		at := heap.Pop(open).(entry).state
		if closed[at] {
			continue
		}
		closed[at] = true
		p, heading := point(at), angle(at)
		if p.Distance(goal) <= CellSize*1.5 && g.Transition(p, heading, goal) {
			path := []Point{goal}
			for at != root {
				path = append(path, point(at))
				at = parents[at]
			}
			path = append(path, start)
			for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
				path[i], path[j] = path[j], path[i]
			}
			// Only remove collinear points. Arbitrary shortcuts can introduce a turn
			// whose corner sweep was not checked during the search.
			out := []Point{start}
			for i := 1; i < len(path)-1; i++ {
				before, after := Heading(out[len(out)-1], path[i]), Heading(path[i], path[i+1])
				if path[i].Distance(path[i+1]) < 1e-9 || math.Abs(math.Remainder(after-before, 2*math.Pi)) < 1e-8 {
					continue
				}
				out = append(out, path[i])
			}
			out = append(out, goal)
			length := 0.0
			for i := 1; i < len(out); i++ {
				length += out[i-1].Distance(out[i])
			}
			if length > MaxRouteLength {
				return nil, errors.New("This route is longer than 12 metres. Choose a closer destination.")
			}
			return out, nil
		}
		for h, d := range directions {
			next := routeState{Cell{at.cell.X + d.X, at.cell.Y + d.Y}, h}
			q := point(next)
			if closed[next] || start.Distance(q) > MaxDistance+1 {
				continue
			}
			nextCost := cost[at] + p.Distance(q)
			if old, ok := cost[next]; ok && old <= nextCost {
				continue
			}
			if !transition(at, h, d) {
				continue
			}
			cost[next] = nextCost
			parents[next] = at
			heap.Push(open, entry{next, nextCost + q.Distance(goal)})
		}
	}
	return nil, errors.New("No route with room for Go2's footprint and turns through clear floor.")
}

// Alignment converts robot odometry XY into the site's right-handed Y-up
// coordinates, represented here as (site X, -site Z).
type Alignment struct {
	Origin, Site Point
	Rotation     float64
}

func (a Alignment) ToSite(p Point) Point {
	c, s := math.Cos(a.Rotation), math.Sin(a.Rotation)
	x, y := p.X-a.Origin.X, p.Y-a.Origin.Y
	return Point{a.Site.X + c*x - s*y, a.Site.Y + s*x + c*y}
}
func (a Alignment) ToRobot(p Point) Point {
	c, s := math.Cos(a.Rotation), math.Sin(a.Rotation)
	x, y := p.X-a.Site.X, p.Y-a.Site.Y
	return Point{a.Origin.X + c*x + s*y, a.Origin.Y - s*x + c*y}
}

// The physical Go2 ignores forward requests below roughly 0.5 m/s. Use its
// hardware-tested 0.65 m/s walking rate until stopping; a lower proportional
// command is not a slow gait. Do not lower, taper or special-case discovery
// without an explicit user request and validation on a real Go2. Adjust paths
// or stopping plans to fit space, never these speeds merely to reduce clearance.
const WalkingSpeed = .65

// Preserve the hardware-tested 0.8 rad/s rate for route and localization turns.
// Changes require an explicit user request and validation on a real Go2.
// Small corrections stop at the heading tolerance instead of tapering into
// rejected SDK velocities.
const TurningSpeed = .8

// Cover the 500ms MOVE lease, braking at 1 rad/s² and 0.05rad tolerance.
const TurnStoppingAngle = TurningSpeed*.5 + TurningSpeed*TurningSpeed/2 + .05

func Velocity(position Point, yaw float64, target Point) (forward, turn float64) {
	if position.Distance(target) <= .04 {
		return 0, 0
	}
	error := math.Remainder(math.Atan2(target.Y-position.Y, target.X-position.X)-yaw, 2*math.Pi)
	if math.Abs(error) < .04 {
		return WalkingSpeed, 0
	}
	return 0, math.Copysign(TurningSpeed, error)
}
