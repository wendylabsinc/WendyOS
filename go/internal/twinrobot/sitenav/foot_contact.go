package sitenav

import (
	"math"
	"time"
)

// The Go2 lowstate stream supplies the four loads and the twelve leg encoder
// angles in FR, FL, RR, RL order. Some firmware zeros the corresponding sport
// state fields. Lowstate may omit its tick, so require a sustained contact
// across distinct timestamped sport poses even when a tick is present.
type footContacts struct {
	feet     [4]plantedFoot
	received time.Time
	pose     Pose
	tick     uint32
	hasTick  bool
}

type plantedFoot struct {
	anchor, sole               Vertex
	firstCapture, firstReceipt time.Time
}

const (
	footPairWindow = 100 * time.Millisecond
	footMaxAge     = 200 * time.Millisecond
	footSettleTime = 100 * time.Millisecond
	go2SoleRadius  = .022
	// Raw lowstate sensor counts. Standing on the tested Go2 gives 86-94.
	// Require sustained substantial loading as well as a stationary sole at floor height.
	minFootLoad = 60
)

func (f *footContacts) update(q []float64, force []int16, tick *uint32, received time.Time, pose Pose) {
	if len(q) != 12 || len(force) != 4 || received.IsZero() || !pose.Position.Valid() ||
		!finite(pose.Yaw) || !finite(pose.Roll) || !finite(pose.Pitch) || !finite(pose.Height) ||
		pose.Received.Sub(received).Abs() > footPairWindow || pose.Captured.Sub(received).Abs() > footPairWindow {
		*f = footContacts{}
		return
	}

	if !f.received.IsZero() {
		// Duplicates and clock rollback cannot extend contact evidence.
		if !received.After(f.received) || pose.Captured.Before(f.pose.Captured) {
			f.feet = [4]plantedFoot{}
			return
		}
		if received.Sub(f.received) > footMaxAge || f.hasTick != (tick != nil) || tick != nil && *tick < f.tick {
			// Begin a new settling interval after reboot or uint32 wrap.
			f.feet = [4]plantedFoot{}
		} else if tick != nil && *tick == f.tick {
			f.feet = [4]plantedFoot{}
			return
		}
	}
	f.received, f.pose, f.hasTick = received, pose, tick != nil
	if tick != nil {
		f.tick = *tick
	}
	for leg := range f.feet {
		foot := &f.feet[leg]
		sole, valid := go2Sole(pose, leg, q[3*leg:3*leg+3])
		if !valid || force[leg] < minFootLoad || force[leg] == math.MaxInt16 {
			*foot = plantedFoot{}
			continue
		}
		shift := math.Hypot(math.Hypot(sole.X-foot.anchor.X, sole.Y-foot.anchor.Y), sole.Z-foot.anchor.Z)
		if foot.firstCapture.IsZero() || shift > .01 {
			*foot = plantedFoot{anchor: sole, firstCapture: pose.Captured, firstReceipt: received}
		}
		foot.sole = sole
	}
}

// soles returns contacts in the odometry frame at the measured floor height.
// A changed pose, a missed stream or a single impact cannot establish support.
func (f *footContacts) soles(pose Pose, floor float64, now time.Time) []Vertex {
	if !finite(floor) || !pose.Position.Valid() || !finite(pose.Height) || !finite(pose.Roll) || !finite(pose.Pitch) || !finite(pose.Yaw) ||
		!freshWithin(f.received, now, footMaxAge) || !freshWithin(pose.Received, now, footMaxAge) ||
		!freshWithin(pose.Captured, now, footMaxAge) || pose.Captured.Sub(f.pose.Captured).Abs() > footPairWindow ||
		pose.Position.Distance(f.pose.Position) > .01 || math.Abs(pose.Height-f.pose.Height) > .01 ||
		math.Abs(pose.Roll-f.pose.Roll) > .02 || math.Abs(pose.Pitch-f.pose.Pitch) > .02 ||
		math.Abs(math.Remainder(pose.Yaw-f.pose.Yaw, 2*math.Pi)) > .02 {
		return nil
	}
	var soles []Vertex
	for _, foot := range f.feet {
		if !foot.firstCapture.IsZero() && f.pose.Captured.Sub(foot.firstCapture) >= footSettleTime &&
			f.received.Sub(foot.firstReceipt) >= footSettleTime && math.Abs(foot.sole.Z-floor) <= .06 {
			soles = append(soles, foot.sole)
		}
	}
	return soles
}

func go2HipMount(leg int) Point {
	mount := Point{.1934, -.0465}
	if leg >= 2 {
		mount.X = -mount.X
	}
	if leg%2 == 1 {
		mount.Y = -mount.Y
	}
	return mount
}

// go2Sole applies the hip (X), thigh (Y), and calf (Y) joint transforms
// from Unitree's go2_description. Its foot collision sphere has a -2 mm X
// offset in the calf frame and a 22 mm radius.
// https://github.com/unitreerobotics/unitree_ros/blob/master/robots/go2_description/urdf/go2_description.urdf
func go2Sole(pose Pose, leg int, q []float64) (Vertex, bool) {
	hip, thigh, calf := q[0], q[1], q[2]
	mount := go2HipMount(leg)
	thighMin, thighMax := -1.5708, 3.4907
	if leg >= 2 {
		thighMin, thighMax = -.5236, 4.5379
	}
	if !finite(hip) || !finite(thigh) || !finite(calf) || math.Abs(hip) > 1.0472 || thigh < thighMin || thigh > thighMax || calf < -2.7227 || calf > -.83776 {
		return Vertex{}, false
	}
	side := math.Copysign(1, mount.Y)
	sh, ch := math.Sincos(hip)
	st, ct := math.Sincos(thigh)
	sk, ck := math.Sincos(thigh + calf)
	x := mount.X - .213*(st+sk) - .002*ck
	z := -.213*(ct+ck) + .002*sk
	y := mount.Y + ch*side*.0955 - sh*z
	z = sh*side*.0955 + ch*z

	sr, cr := math.Sincos(pose.Roll)
	sp, cp := math.Sincos(pose.Pitch)
	sy, cy := math.Sincos(pose.Yaw)
	y, z = cr*y-sr*z, sr*y+cr*z
	x, z = cp*x+sp*z, -sp*x+cp*z
	return Vertex{pose.Position.X + cy*x - sy*y, pose.Position.Y + sy*x + cy*y, pose.Height + z - go2SoleRadius}, true
}
