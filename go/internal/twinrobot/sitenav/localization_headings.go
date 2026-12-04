package sitenav

import "math"

const localizationLookRays = 13 // Five-degree spacing across a sixty-degree view.

type predictedSurface struct {
	architecture bool
	distance     float64 // Zero when the map has no return within range.
	tangent      float64 // Relative to the ray, modulo pi.
}

// ScoreLocalizationHeadings predicts which looks can distinguish competing
// registrations in one room. Fits, in best-first order, describe the same scan
// as odomYaw. Offsets are signed radians from robot forward. Scores are in
// [0,1], in offset order; nil means the map predicts no supported difference.
// The prediction ranks views only. It supplies no alignment or motion clearance.
func ScoreLocalizationHeadings(model *LayeredRoom, fits []RegistrationFit, odomYaw float64, offsets []float64) []float64 {
	if model == nil || !finite(odomYaw) || len(offsets) == 0 || len(offsets) > 72 {
		return nil
	}
	var poses []PoseCandidate
	var bestCost float64
	for _, fit := range fits[:min(24, len(fits))] {
		if (!fit.Valid && !fit.Plausible) || !fit.Pose.Position.Valid() || !finite(fit.Pose.Rotation) || !finite(fit.Cost) {
			continue
		}
		if len(poses) == 0 {
			bestCost = fit.Cost
		} else if !CompetingFit(bestCost, fit.Cost) {
			break
		}
		distinct := true
		for _, pose := range poses {
			if compatiblePose(pose, fit.Pose) {
				distinct = false
				break
			}
		}
		if distinct {
			poses = append(poses, fit.Pose)
			if len(poses) == 6 {
				break
			}
		}
	}
	if len(poses) < 2 {
		return nil
	}
	// Compare a low section through chair/cabinet sides and a higher section
	// above most counters. Each section has its own line of sight.
	bands := [...]int{heightBand(.5), heightBand(1.)}
	scores := make([]float64, len(offsets))
	informative := false
	for i, offset := range offsets {
		if !finite(offset) {
			continue
		}
		var total float64
		for _, band := range bands {
			if band >= len(model.Walls) || band >= len(model.Objects) {
				continue
			}
			var views [6][localizationLookRays]predictedSurface
			for p, pose := range poses {
				for r := range views[p] {
					angle := odomYaw + pose.Rotation + offset + float64(r-localizationLookRays/2)*(math.Pi/36)
					views[p][r] = firstVisibleSurface(&model.Walls[band], &model.Objects[band], pose.Position, angle)
				}
				for other := 0; other < p; other++ {
					total += viewDisagreement(views[p], views[other])
				}
			}
		}
		pairs := len(poses) * (len(poses) - 1) / 2
		scores[i] = total / float64(len(bands)*pairs)
		informative = informative || scores[i] > 0
	}
	if !informative {
		return nil
	}
	return scores
}

func firstVisibleSurface(walls, objects *RoomMap, origin Point, heading float64) predictedSurface {
	s, c := math.Sincos(heading)
	for depth := .05; depth <= 7; {
		p := Point{origin.X + c*depth, origin.Y + s*depth}
		d, id := walls.nearestSurface(p)
		target := walls
		if od, oid := objects.nearestSurface(p); od < d {
			d, id, target = od, oid, objects
		}
		// The section stores 5 cm samples on a 5 cm grid. Account for both
		// rounding errors when advancing along a ray or declaring a hit.
		const tolerance = .07
		if id >= 0 && d <= tolerance*tolerance {
			dir := target.surfaces[id].direction
			return predictedSurface{architecture: target == walls, distance: depth, tangent: math.Atan2(dir.Y, dir.X) - heading}
		}
		depth += math.Max(.04, math.Sqrt(d)-tolerance)
	}
	return predictedSurface{}
}

func viewDisagreement(a, b [localizationLookRays]predictedSurface) float64 {
	var previous, total float64
	for i, first := range a {
		second := b[i]
		difference := 0.
		if first.distance > 0 && second.distance > 0 {
			// Compare observable depths and orientations. Separate labels or
			// surface IDs can describe indistinguishable walls or furniture.
			rangeDiff := math.Max(0, math.Abs(first.distance-second.distance)-.20)
			angle := math.Abs(math.Remainder(first.tangent-second.tangent, math.Pi))
			angleDiff := math.Max(0, angle-math.Pi/12) / (math.Pi / 3)
			difference = math.Min(1, math.Max(rangeDiff, angleDiff))
		}
		// A cabinet end or doorway spans neighboring bearings. A single
		// differing ray can come from clutter or a grazing mesh edge.
		total += math.Min(previous, difference)
		previous = difference
	}
	return total / float64(len(a)-1)
}

// WallLookScores ranks bearings for an additional viewpoint when furniture or
// camera evidence helped resolve a single architectural wall direction.
func (m *LayeredRoom) WallLookScores(fit RegistrationFit, yaw float64, offsets []float64) []float64 {
	if fit.WallDirections != 1 {
		return nil
	}
	scores := make([]float64, len(offsets))
	for i, offset := range offsets {
		for _, band := range []int{heightBand(.5), heightBand(1)} {
			previous := 0.
			for r := range localizationLookRays {
				heading := yaw + fit.Pose.Rotation + offset + float64(r-localizationLookRays/2)*math.Pi/36
				hit := firstVisibleSurface(&m.Walls[band], &m.Objects[band], fit.Pose.Position, heading)
				value := 0.
				if hit.architecture {
					s, c := math.Sincos(heading + hit.tangent)
					if math.Abs(s*fit.wallDirection.X-c*fit.wallDirection.Y) > .342 {
						value = 1 - hit.distance/7
					}
				}
				scores[i] += math.Min(value, previous) / (2 * (localizationLookRays - 1))
				previous = value
			}
		}
	}
	return scores
}
