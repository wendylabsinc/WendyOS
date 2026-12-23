package sitenav

import (
	"context"
	"errors"
	"math"
	"slices"
)

type VisualHint struct {
	Frame    string  `json:"-"` // Internal coordinate frame for multi-room searches.
	Position Point   `json:"position"`
	Yaw      float64 `json:"yaw"`
	At       float64 `json:"at"`
	Inliers  int     `json:"inliers"`
	Residual float64 `json:"residual"`
}

type RegistrationInput struct {
	Cloud      SurfaceCloud
	Pose       Pose
	ClearFloor []Point
	Obstacles  []Point
	Visual     *VisualHint
	Reference  []Surface
}

type RegistrationFit struct {
	WallDirections     int `json:"wallDirections,omitempty"` // Independent directions supported by architectural planes alone.
	wallDirection      Point
	structuralCost     float64 // Cost before whole-tabletop patch preferences.
	tabletopAnchored   bool
	NeedsCorroboration bool          `json:"needsCorroboration"`
	Pose               PoseCandidate `json:"pose"`
	Architecture       int           `json:"architecture"`
	Furniture          int           `json:"furniture"`
	Reference          int           `json:"reference"`
	Directions         int           `json:"directions"`
	Cost               float64       `json:"cost"`
	Valid              bool          `json:"valid"`
	Plausible          bool          `json:"plausible"`
	Rejection          string        `json:"rejection,omitempty"`
	Classes            []int         `json:"classes"` // 0 rejected, 1 architecture, 2 furniture, 3 saved scan
}

type LayeredRoom struct {
	Base           RoomMap
	Walls, Objects []RoomMap
	furnitureMesh  []Triangle
	chairs         []ChairVolume
	tops           furnitureTops
}

func NewLayeredRoom(architecture, furniture []Triangle) (LayeredRoom, error) {
	base, err := RoomFromMesh(architecture)
	if err != nil {
		return LayeredRoom{}, err
	}
	for _, t := range furniture {
		for _, p := range t {
			if !finite(p.X) || !finite(p.Y) || !finite(p.Z) || max(math.Abs(p.X), math.Abs(p.Y), math.Abs(p.Z)) > 1000 {
				return LayeredRoom{}, errors.New("Invalid room coordinates.")
			}
		}
	}
	model := LayeredRoom{Base: base, furnitureMesh: slices.Clone(furniture)}
	var floors []Triangle
	for _, t := range architecture {
		_, up := triangleArea(t)
		if up > .98 && math.Abs((t[0].Y+t[1].Y+t[2].Y)/3-base.FloorY) < .06 {
			floors = append(floors, t)
		}
	}
	for _, height := range surfaceHeights {
		walls, e := roomFromMeshAtHeight(architecture, height)
		if e != nil {
			walls = RoomMap{}
		}
		objects, e := roomFromMeshAtHeight(append(append([]Triangle(nil), floors...), furniture...), height)
		if e != nil {
			objects = RoomMap{}
		}
		model.Walls = append(model.Walls, walls)
		model.Objects = append(model.Objects, objects)
	}
	for _, t := range furniture {
		_, up := triangleArea(t)
		if up > .95 && (t[0].Y+t[1].Y+t[2].Y)/3 > base.FloorY+.3 {
			model.tops.add(t)
		}
	}
	return model, nil
}

func heightBand(z float64) int {
	best := 0
	for i := range surfaceHeights {
		if math.Abs(surfaceHeights[i]-z) < math.Abs(surfaceHeights[best]-z) {
			best = i
		}
	}
	return best
}

// RegisterSurfaces keeps height, semantic class and surface direction throughout
// search. Furniture is supporting evidence, never equivalent to architecture.
// Returned alternatives are hypotheses, not permission to align or move.
func RegisterSurfaces(ctx context.Context, model LayeredRoom, input RegistrationInput) ([]RegistrationFit, error) {
	return registerSurfaces(ctx, model, input, nil)
}

// TrackSurfaces refines an already confirmed alignment. The prior limits the
// search region, but cannot replace architectural evidence or resolve ambiguity.
func TrackSurfaces(ctx context.Context, model LayeredRoom, input RegistrationInput, prior PoseCandidate) ([]RegistrationFit, error) {
	if !prior.Position.Valid() || !finite(prior.Rotation) {
		return nil, errors.New("Invalid tracking prior.")
	}
	return registerSurfaces(ctx, model, input, &prior)
}

func registerSurfaces(ctx context.Context, model LayeredRoom, input RegistrationInput, prior *PoseCandidate) ([]RegistrationFit, error) {
	if len(input.Cloud.Surfaces) < 24 {
		return nil, errors.New("Waiting for more observed surface structure.")
	}
	if len(input.Cloud.Surfaces) > 900 || len(input.Reference) > 3000 || len(input.Obstacles) > maxLocalizationObstacles {
		return nil, errors.New("Localization map exceeds its bounded sample budget.")
	}
	if !input.Pose.Position.Valid() || !finite(input.Cloud.Floor) {
		return nil, errors.New("Invalid scan origin or floor.")
	}
	scan := input.Cloud.Surfaces
	for _, p := range scan {
		if !finite(p.Position.Z) || !finite(p.Direction.X) || !finite(p.Direction.Y) || !(Point{p.Position.X, p.Position.Y}).Valid() {
			return nil, errors.New("Invalid surface observation.")
		}
	}
	// A reference map is an optional geometric target. It contains past observed
	// surfaces in site coordinates, not navigable cells and not a prior pose vote.
	reference, referenceErr := newSurfaceReferenceIndex(input.Reference)
	if referenceErr != nil {
		return nil, referenceErr
	}
	freeCells := map[Cell]bool{}
	for _, p := range input.ClearFloor {
		if p.Valid() {
			freeCells[cell(p)] = true
		}
	}
	var free []Point
	for k := range freeCells {
		interior := true
		for dy := -1; dy <= 1; dy++ {
			for dx := -1; dx <= 1; dx++ {
				interior = interior && freeCells[Cell{k.X + dx, k.Y + dy}]
			}
		}
		if interior {
			free = append(free, center(k))
		}
	}
	var interior []Point
	if len(input.Obstacles) >= 24 {
		interior = clearPatchCenters(free, freeCells, input.Pose.Position)
	}
	// Sort all map-derived samples before capping so a packet replay is stable.
	sortPoints(free)
	if len(free) > 160 {
		all := free
		free = make([]Point, 160)
		for i := range free {
			free[i] = all[i*len(all)/len(free)]
		}
	}
	// Every search candidate uses the same scan origin and height layers. Resolve
	// these once instead of subtracting and selecting layers for every trial pose.
	type preparedSurface struct {
		x, y, z        float64
		walls, objects *RoomMap
	}
	var prepared [900]preparedSurface
	horizontalCount := 0
	for i, sample := range scan {
		p := &prepared[i]
		p.x, p.y = sample.Position.X-input.Pose.Position.X, sample.Position.Y-input.Pose.Position.Y
		p.z = model.Base.FloorY + sample.Position.Z - input.Cloud.Floor
		if sample.Horizontal {
			horizontalCount++
		} else {
			band := heightBand(sample.Position.Z - input.Cloud.Floor)
			p.walls, p.objects = &model.Walls[band], &model.Objects[band]
		}
	}
	// Many horizontal returns can come from seats and other unmapped objects.
	// Bound their share of the point residual independently of the trial pose.
	horizontalWeight := math.Min(.2, .1*float64(max(1, len(scan)-horizontalCount))/float64(max(1, horizontalCount)))
	obstacles := make([]Point, 0, len(input.Obstacles))
	for _, p := range input.Obstacles {
		if !p.Valid() {
			return nil, errors.New("Invalid localization obstacle.")
		}
		obstacles = append(obstacles, Point{p.X - input.Pose.Position.X, p.Y - input.Pose.Position.Y})
	}
	patches := furniturePatches(scan, input.Pose, model.Base.FloorY-input.Cloud.Floor)
	bodyHeight := model.Base.FloorY + input.Pose.Height - input.Cloud.Floor
	furniture := furnitureSection(model.furnitureMesh, bodyHeight)
	evaluate := func(c PoseCandidate, stride int, details bool) RegistrationFit {
		out := RegistrationFit{Pose: c}
		if !model.Base.onFloor(c.Position) || model.overlapsChair(c.Position, input.Pose.Yaw+c.Rotation, bodyHeight) {
			out.Pose.RMS = 1
			out.Pose.cost = 1
			out.Cost = 1
			return out
		}
		sn, cs := math.Sincos(c.Rotation)
		type group struct {
			points       []Point
			direction    Point
			offset       float64
			architecture bool
			columns      map[Cell]bool
		}
		groups := map[[3]int]*group{}
		cost, total, weight, inliers := 0., 0., 0., 0.
		referenceWeight := 0.0
		if details {
			out.Classes = make([]int, len(scan))
		}
		for i := 0; i < len(scan); i += stride {
			sample := scan[i]
			p := &prepared[i]
			q := Vertex{c.Position.X + cs*p.x - sn*p.y, c.Position.Y + sn*p.x + cs*p.y, p.z}
			direction := Point{cs*sample.Direction.X - sn*sample.Direction.Y, sn*sample.Direction.X + cs*sample.Direction.Y}
			d, kind := .0625, 0
			residual := .36
			var matched wallSurface
			sampleWeight := 1.
			if sample.Horizontal {
				sampleWeight = horizontalWeight
				td := model.tops.distance(q)
				residual = td
				if td < .04 {
					d = .025 + .4*td
					kind = 2
				}
			}
			if !sample.Horizontal {
				for class, m := range [2]*RoomMap{p.walls, p.objects} {
					if m.width == 0 {
						continue
					}
					distance, id := m.nearestSurface(Point{q.X, q.Y})
					residual = math.Min(residual, distance)
					if id < 0 || distance > .04 {
						continue
					}
					wall := m.surfaces[id]
					if math.Abs(direction.X*wall.direction.X+direction.Y*wall.direction.Y) < .966 {
						continue
					}
					value := distance
					if class == 1 {
						value = .025 + .4*distance
					}
					if value < d {
						d = value
						kind = class + 1
						matched = wall
					}
				}
			}
			cost += sampleWeight * d
			total += sampleWeight * residual
			weight += sampleWeight
			if kind != 0 {
				inliers += sampleWeight
				if kind == 1 {
					out.Architecture++
				}
				if kind == 2 {
					out.Furniture++
				}
			}
			// A saved scan inherits the pose used to store it. It can rank
			// model fits, but matching it again cannot add measured support
			// for the pose that generated it.
			if details && kind == 0 && len(reference.points) > 0 {
				rd, _ := reference.distance(q, direction, sample.Horizontal)
				if rd < .04 {
					kind = 3
					out.Reference++
					referenceWeight += sampleWeight
				}
			}
			if details {
				out.Classes[i] = kind
			}
			if details && !sample.Horizontal && (kind == 1 || kind == 2) {
				angle := math.Atan2(matched.direction.Y, matched.direction.X)
				offset := matched.offset
				if angle < 0 {
					angle += math.Pi
					offset = -offset
				}
				k := [3]int{kind, int(math.Round(angle / (math.Pi / 18))), int(math.Round(offset / .15))}
				g := groups[k]
				if g == nil {
					g = &group{direction: matched.direction, offset: matched.offset, architecture: kind == 1, columns: map[Cell]bool{}}
					groups[k] = g
				}
				ck := cell(Point{q.X, q.Y})
				if !g.columns[ck] {
					g.points = append(g.points, Point{q.X, q.Y})
					g.columns[ck] = true
				}
			}
		}
		out.Pose.Coverage = inliers / weight
		out.Pose.RMS = math.Sqrt(total / weight)
		cost /= weight
		conflicts := 0
		for _, p := range free {
			x, y := p.X-input.Pose.Position.X, p.Y-input.Pose.Position.Y
			q := Point{c.Position.X + cs*x - sn*y, c.Position.Y + sn*x + cs*y}
			if model.Base.distanceSquared(q) < .075*.075 {
				conflicts++
			}
		}
		if len(free) >= 24 {
			out.Pose.floorConflict = float64(conflicts) / float64(len(free))
			cost += out.Pose.floorConflict * .25
		}
		visualAgrees := false
		if v := input.Visual; v != nil {
			distance := c.Position.Distance(v.Position)
			angle := math.Abs(math.Remainder(input.Pose.Yaw+c.Rotation-v.Yaw, 2*math.Pi))
			cost += .018 * math.Min(4, distance*distance/(.4*.4)+angle*angle/(.2*.2))
			visualAgrees = distance < .6 && angle < .3
		}
		structuralCost := cost
		out.structuralCost = structuralCost
		first, second := model.patchAgreement(patches, c.Position, cs, sn)
		if len(patches) > 0 {
			// Rank complete patches independently of point density. The penalty
			// also separates furniture matches in geometrically identical rooms.
			cost = cost*(1-.32*first*first-.16*second*second) + .008*(1-first*first)
		}
		// Low returns include clutter. Use their overall layout to rank poses
		// without counting any of them as fitted wall directions.
		if len(obstacles) >= 24 {
			var residual float64
			for i := 0; i < len(obstacles); i += stride {
				p := obstacles[i]
				q := Point{c.Position.X + cs*p.X - sn*p.Y, c.Position.Y + sn*p.X + cs*p.Y}
				d := model.Walls[0].distanceSquared(q)
				if model.Objects[0].width > 0 {
					d = math.Min(d, model.Objects[0].distanceSquared(q))
				}
				residual += math.Min(d, .25*.25)
			}
			cost += .25 * residual / float64((len(obstacles)+stride-1)/stride)
		}
		// Keep the entire reference preference below the competing-pose margin.
		cost -= .001 * referenceWeight / weight
		out.Pose.cost = cost
		out.Cost = cost
		if details {
			var supported []*group
			wallSupport := 0
			for _, g := range groups {
				direction, planar := planarWallDirection(g.points)
				if len(g.points) < 6 || !planar || math.Abs(direction.X*g.direction.X+direction.Y*g.direction.Y) < .966 {
					continue
				}
				supported = append(supported, g)
				if g.architecture {
					out.WallDirections = 1
					// Use the broadest measured plane for the next look. Break
					// equal-support ties deterministically across map iteration.
					if n := len(g.points); n > wallSupport || n == wallSupport && (g.direction.X < out.wallDirection.X || g.direction.X == out.wallDirection.X && g.direction.Y < out.wallDirection.Y) {
						wallSupport, out.wallDirection = n, g.direction
					}
				}
			}
			if len(supported) > 0 {
				out.Directions = 1
			}
			for i, a := range supported {
				for _, b := range supported[i+1:] {
					if math.Abs(a.direction.X*b.direction.Y-a.direction.Y*b.direction.X) > .342 {
						out.Directions = 2
						if a.architecture && b.architecture {
							out.WallDirections = 2
						}
					}
				}
			}
			// Independently observed architecture anchors furniture and saved scans.
			anchored := out.WallDirections > 0 && out.Architecture >= 12
			// A well-fitting parallel-wall explanation remains a competing pose,
			// even though it cannot establish position by itself. Discarding it
			// would let a worse corner match appear uniquely determined.
			wallFit := anchored && out.Directions >= 1 && structuralCost < .045 && out.Pose.floorConflict <= .05
			topConstrainsPosition := false
			if wallFit && first >= .8 {
				for _, g := range supported {
					if !g.architecture {
						continue
					}
					// A wall fixes heading and cross-wall position. To resolve the
					// remaining translation, the same measured patches must lose
					// support when slid along the wall in either direction.
					if model.constrainsAlongWall(patches, c.Position, g.direction, cs, sn, first+.5*second) {
						topConstrainsPosition = true
						break
					}
				}
			}
			// Distinct tabletop edges can corroborate a partially occluded wall.
			coverage := out.Pose.Coverage
			if topConstrainsPosition {
				// Compare two independent measurements: individual surfaces and
				// coverage of a spatially constraining patch. Furniture accounts
				// for at most one fifth of this acceptance score.
				coverage = .8*coverage + .2*first
			}
			coverageOK := coverage >= .5
			out.Plausible = wallFit && coverageOK
			out.Valid = out.Plausible && (out.Directions >= 2 || visualAgrees || topConstrainsPosition)
			// A door-sized plane can supply the only cross-wall direction and
			// make a shifted corner look convincing. Test loss of each supported
			// plane; fragile geometry needs independent camera or view evidence.
			robust := len(supported) >= 3
			for omitted := range supported {
				independentDirections := false
				for _, a := range supported {
					if sameSupportPlane(a.direction, a.offset, supported[omitted].direction, supported[omitted].offset) || !a.architecture {
						continue
					}
					for _, b := range supported {
						if sameSupportPlane(b.direction, b.offset, supported[omitted].direction, supported[omitted].offset) || !b.architecture {
							continue
						}
						if math.Abs(a.direction.X*b.direction.Y-a.direction.Y*b.direction.X) > .342 {
							independentDirections = true
						}
					}
				}
				robust = robust && independentDirections
			}
			// A tabletop can rank positions along one wall, but noisy patch
			// boundaries are not independent architectural evidence. Keep that
			// single-wall explanation provisional until another view or a
			// verified camera resolves it. Corners retain the tabletop support.
			out.NeedsCorroboration = !robust && !visualAgrees && (!topConstrainsPosition || out.WallDirections < 2)
			out.tabletopAnchored = topConstrainsPosition
			switch {
			case out.Directions == 0:
				out.Rejection = "Matched surface points do not span a reliable wall direction."
			case !anchored:
				out.Rejection = "No sufficiently broad architectural wall match anchors this position."
			case out.Directions < 2 && !visualAgrees && !topConstrainsPosition:
				out.Rejection = "Only parallel surface directions match. This view still fits several positions along the wall."
			case out.Pose.floorConflict > .05:
				out.Rejection = "This alignment places observed clear floor across room walls."
			case !coverageOK:
				out.Rejection = "Too few observed surfaces match this room position."
			case structuralCost >= .045:
				out.Rejection = "The alignment error is too large for the observed surfaces and available camera evidence."
			}
		}
		return out
	}
	stride := max(1, (len(scan)+179)/180)
	var raw []PoseCandidate
	var err error
	if prior != nil {
		raw, err = trackRoom(ctx, *prior, func(c PoseCandidate) PoseCandidate { return evaluate(c, 1, false).Pose })
	} else {
		raw, err = searchRoom(ctx, model.Base, func(c PoseCandidate) PoseCandidate { return evaluate(c, 1, false).Pose }, func(c PoseCandidate) PoseCandidate { return evaluate(c, stride, false).Pose }, func(c PoseCandidate) bool { return c.cost < .09 && c.Coverage >= .25 })
	}
	if err != nil {
		return nil, err
	}
	var results []RegistrationFit
	conflictingCost := math.Inf(1)
	for _, c := range raw {
		fit := evaluate(c, 1, true)
		if fit.Plausible && model.Walls[0].crossesClearFloor(c, interior) {
			fit.Valid, fit.Plausible = false, false
			fit.Rejection = "This alignment puts a room wall through a measured patch of clear floor."
		}
		if (fit.Valid || fit.Plausible) && insideFurniture(furniture, c.Position) {
			conflictingCost = math.Min(conflictingCost, fit.Cost)
			fit.Valid, fit.Plausible = false, false
			fit.Rejection = "This position would place Go2 inside mapped furniture."
		}
		results = append(results, fit)
	}
	// Furniture receives a weaker search score than architecture. That preference
	// cannot resolve two geometrically indistinguishable explanations: a desk
	// corner can also fit an unrelated room corner. Keep that ambiguity unless
	// an independent camera pose agrees with the architectural explanation.
	for i := range results {
		fit := &results[i]
		if !fit.Valid {
			continue
		}
		// Removing the best wall match because it intersects furniture must
		// not turn a weaker, unrelated room position into a confident match.
		if CompetingFit(fit.Cost, conflictingCost) {
			fit.Valid = false
			fit.Rejection = "The observed geometry also fits a position inside mapped furniture. Another view is needed."
			continue
		}
		if v := input.Visual; v != nil && fit.Pose.Position.Distance(v.Position) < .6 && math.Abs(math.Remainder(input.Pose.Yaw+fit.Pose.Rotation-v.Yaw, 2*math.Pi)) < .3 {
			continue
		}
		// A table patch can rank positions along one wall, but a strong patch
		// score must not hide another architectural explanation of the same
		// scan. Compare the fits before that preference. If geometry alone
		// still competes, retain the hypothesis and seek an independent view.
		if fit.WallDirections == 1 && fit.tabletopAnchored {
			for _, other := range results {
				if other.Plausible && other.WallDirections > 0 && !compatiblePose(fit.Pose, other.Pose) &&
					CompetingFit(fit.structuralCost, other.structuralCost) {
					fit.NeedsCorroboration = true
					break
				}
			}
		}
		for _, other := range results {
			if other.Furniture == 0 || other.Architecture >= 12 || other.Pose.Coverage < math.Max(.8, fit.Pose.Coverage-.05) || other.Pose.RMS > fit.Pose.RMS+.03 {
				continue
			}
			if compatiblePose(fit.Pose, other.Pose) {
				continue
			}
			fit.Valid = false
			fit.Rejection = "The same observed shape also fits furniture elsewhere in the room. More distinct geometry or a verified camera match is needed."
			break
		}
	}
	return results, nil
}

// Height bands and saved references can label one physical plane more than once.
// Removing a plane must remove those aliases as well.
func sameSupportPlane(a Point, ao float64, b Point, bo float64) bool {
	dot := a.X*b.X + a.Y*b.Y
	if math.Abs(dot) < .966 {
		return false
	}
	if dot < 0 {
		bo = -bo
	}
	return math.Abs(ao-bo) < .25
}
