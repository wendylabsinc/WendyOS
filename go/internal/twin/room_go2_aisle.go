package twin

import (
	"math"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/displayregistration"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// fitDisplayAisle consumes only advancing physical map and odometry pairs. The
// caller owns room identity, explicit area selection and track continuity.
func fitDisplayAisle(reading twinrobot.SensorReading, profile displayregistration.Aisle) (roomGo2Pose, bool) {
	if !sitenav.Fresh(reading.DisplayObserved, time.Now()) {
		return roomGo2Pose{}, false
	}
	p := reading.DisplayOdometry
	fit, ok := displayregistration.Register(reading.DisplayScan, p.Position, p.Yaw, profile)
	if !ok || !sitenav.Fresh(reading.DisplayObserved, time.Now()) {
		return roomGo2Pose{}, false
	}
	return roomGo2Pose{X: fit.Position.X, Y: fit.Position.Y, Heading: fit.Heading}, true
}

const aisleFixLifetime = 20 * time.Second

// A stationary scan-search hint may survive a brief browser pause while the
// native odometry subscription still witnesses every packet.
const aisleHintLifetime = time.Minute

func displayScanOdometry(reading twinrobot.SensorReading) roomGo2Pose {
	p := reading.DisplayOdometry
	return roomGo2Pose{p.Position.X, p.Position.Y, p.Yaw}
}

func closeDisplayPose(a, b roomGo2Pose, metres, degrees float64) bool {
	distance, angle := poseDifference(a, b)
	return distance <= metres && angle <= degrees*math.Pi/180
}

// A marker may track only in the portion of the selected aisle where the
// measured wall/cupboard transition and opposite counter end can be observed.
func insideTrackedAisle(p roomGo2Pose, a displayregistration.Aisle) bool {
	sin, cos := math.Sincos(a.Heading)
	along, right := p.X*cos+p.Y*sin, p.X*sin-p.Y*cos
	d := a.CupboardStart - along
	return d >= .40 && d <= 2.60 && right >= a.WallSide+.10 && right <= a.CounterSide-.10
}

// Verify measured faces in the actual Y-up native room mesh before using an
// operator-supplied profile in Z-up display coordinates. Each support must be
// one vertical planar triangle spanning the indicated side of the corner.
func matchesAisleGeometry(g *RoomLocalizationGeometry, a displayregistration.Aisle) bool {
	if !a.Valid() || g == nil {
		return false
	}
	sin, cos := math.Sincos(a.Heading)
	hasFace := func(mesh []float64, side float64, interval func(lo, hi float64) bool) bool {
		for i := 0; i+9 <= len(mesh); i += 9 {
			lo, hi := math.Inf(1), math.Inf(-1)
			bottom, top := lo, hi
			matches := true
			for j := i; j < i+9; j += 3 {
				x, y, z := mesh[j], mesh[j+1], mesh[j+2]
				if math.Abs(x*sin+z*cos-side) > .035 {
					matches = false
					break
				}
				along := x*cos - z*sin
				lo, hi = math.Min(lo, along), math.Max(hi, along)
				bottom, top = math.Min(bottom, y), math.Max(top, y)
			}
			if matches && top-bottom > .24 && interval(lo, hi) {
				return true
			}
		}
		return false
	}
	return hasFace(g.Architecture, a.WallSide, func(lo, hi float64) bool { return lo < a.CupboardStart-.65 && hi > a.CupboardStart+.2 }) &&
		hasFace(g.Furniture, a.CupboardSide, func(lo, hi float64) bool { return math.Abs(lo-a.CupboardStart) < .04 && hi > lo+.45 }) &&
		hasFace(g.Furniture, a.CounterSide, func(lo, hi float64) bool { return math.Abs(hi-a.CounterEnd) < .04 && lo < hi-.45 })
}

func (t *go2DisplayTrack) refreshDisplayAisle(frame, digest string, reading twinrobot.SensorReading) {
	t.mu.Lock()
	a := t.anchor
	if a != nil && a.held && strings.EqualFold(a.frame, frame) && a.digest == digest {
		t.mu.Unlock()
		t.checkStationaryScene(a, reading)
		return
	}
	if a == nil || a.aisle == nil || a.frame != frame || a.digest != digest || time.Since(a.checked) < 2*time.Second || reading.DisplayObserved.IsZero() {
		t.mu.Unlock()
		return
	}
	profile := *a.aisle
	t.mu.Unlock()
	fit, ok := fitDisplayAisle(reading, profile)
	if !ok {
		return
	}
	var witness []byte
	if len(a.appearance) > 0 && ok {
		witness = observedScene(t.ctx, reading)
	}
	at := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.anchor != a || !sitenav.Fresh(t.latest.at, at) || !sitenav.Fresh(t.latest.received, at) || !sitenav.Fresh(reading.DisplayObserved, at) {
		return
	}
	t.correctDisplayAisle(a, fit, displayScanOdometry(reading), reading.DisplayObserved)
	if t.anchor == a && a.checked.Equal(reading.DisplayObserved) && matchScene(a.appearance, witness) {
		t.lockStationary(a.appearance, at)
	}
}

// Called with the track mutex held. A contradictory positive measurement
// revokes the transform. Reinitialization requires another operator selection.
func (t *go2DisplayTrack) correctDisplayAisle(a *displayAnchor, measured, odom roomGo2Pose, at time.Time) {
	if !at.After(a.checked) {
		return
	}
	predicted := transformDisplayPose(a.room, a.odom, odom)
	age := at.Sub(a.checked)
	if age >= aisleHintLifetime || (age >= aisleFixLifetime && (a.leftStationary || !closeDisplayPose(a.odom, odom, .08, 8))) || !insideTrackedAisle(predicted, *a.aisle) || !closeDisplayPose(predicted, measured, .35, 8) || !insideTrackedAisle(measured, *a.aisle) {
		t.anchor = nil
		return
	}
	if !closeDisplayPose(odom, t.latest.roomGo2Pose, .08, 5) {
		return
	}
	a.room, a.odom, a.checked, a.leftStationary = measured, odom, at, false
}
