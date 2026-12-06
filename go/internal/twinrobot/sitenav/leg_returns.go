package sitenav

import (
	"math"
	"time"
)

// The joint axes and collision solids are in Unitree's go2_description URDF.
// Work in each link's frame so all four legs follow their measured encoders.
type jointRotation struct{ sin, cos float64 }

func jointAngle(angle float64) jointRotation {
	s, c := math.Sincos(angle)
	return jointRotation{s, c}
}

// Rotate a coordinate pair into the joint frame.
func (r jointRotation) inverse(a, b float64) (float64, float64) {
	return r.cos*a + r.sin*b, -r.sin*a + r.cos*b
}

type legShape struct {
	mount            Point
	side             float64
	hip, thigh, calf jointRotation
	soleZ            float64
}

type legFilter struct {
	pose             Pose
	roll, pitch, yaw jointRotation
	legs             [4]legShape
	padding          float64
}

func (o *Observations) scanLegs(capture, receipt time.Time, resolution float64) *legFilter {
	p := o.Pose
	if len(o.Joints) != 12 || resolution > .05+1e-6 ||
		capture.Sub(o.JointsAt).Abs() > footPairWindow || receipt.Sub(o.JointsAt).Abs() > footPairWindow ||
		capture.Sub(p.Captured).Abs() > footPairWindow || receipt.Sub(p.Received).Abs() > footPairWindow {
		return nil
	}
	filter := &legFilter{pose: p, roll: jointAngle(p.Roll), pitch: jointAngle(p.Pitch), yaw: jointAngle(p.Yaw), padding: resolution / 2}
	for i := range filter.legs {
		q := o.Joints[3*i : 3*i+3]
		sole, valid := go2Sole(p, i, q)
		if !valid {
			return nil
		}
		mount := go2HipMount(i)
		filter.legs[i] = legShape{mount: mount, side: math.Copysign(1, mount.Y), hip: jointAngle(q[0]), thigh: jointAngle(q[1]), calf: jointAngle(q[2]), soleZ: sole.Z}
	}
	return filter
}

// The occupancy map gives voxel centers. Allow half a voxel of uncertainty
// at a link surface. Voxels reaching the sole's contact plane are ambiguous
// ground measurements and remain available for floor and drop detection.
func (f *legFilter) contains(p Vertex) bool {
	x, y, z := p.X-f.pose.Position.X, p.Y-f.pose.Position.Y, p.Z-f.pose.Height
	if math.Abs(x) > .75 || math.Abs(y) > .75 || math.Abs(z) > .6 {
		return false
	}
	x, y = f.yaw.inverse(x, y)
	z, x = f.pitch.inverse(z, x)
	y, z = f.roll.inverse(y, z)
	for _, leg := range f.legs {
		if p.Z > leg.soleZ+f.padding && leg.contains(x, y, z, f.padding) {
			return true
		}
	}
	return false
}

var upperCalfTilt = jointAngle(-.2)
var lowerCalfTilt = jointAngle(.05)
var ankleTilt = jointAngle(.53)

// Distance to a capped cylinder, including the corners at the end caps.
func nearCylinder(radial, axial, radius, halfLength, padding float64) bool {
	r := max(0., radial-radius)
	h := max(0., math.Abs(axial)-halfLength)
	return r*r+h*h <= padding*padding
}

func calfCylinder(x, y, z, cx, cz float64, tilt jointRotation, radius, halfLength, padding float64) bool {
	z, x = tilt.inverse(z-cz, x-cx)
	return nearCylinder(math.Hypot(x, y), z, radius, halfLength, padding)
}

func (leg legShape) contains(x, y, z, padding float64) bool {
	x -= leg.mount.X
	y, z = leg.hip.inverse(y-leg.mount.Y, z)
	if nearCylinder(math.Hypot(x, z), y-leg.side*.08, .046, .02, padding) {
		return true
	}
	y -= leg.side * .0955
	if math.Abs(y) > .022+padding {
		return false
	}
	z, x = leg.thigh.inverse(z, x)
	// The thigh box spans the joint centers and is 34 by 24.5 mm across.
	dx := max(0., math.Abs(x)-.017)
	dy := max(0., math.Abs(y)-.01225)
	dz := max(0., z, -.213-z)
	if dx*dx+dy*dy+dz*dz <= padding*padding {
		return true
	}
	z, x = leg.calf.inverse(z+.213, x)
	if calfCylinder(x, y, z, .01, -.06, upperCalfTilt, .013, .06, padding) ||
		calfCylinder(x, y, z, .02, -.148, lowerCalfTilt, .011, .0325, padding) {
		return true
	}
	// The ankle cylinder is attached to the lower calf at (-.01,0,-.04).
	ax := .02 - .01*lowerCalfTilt.cos - .04*lowerCalfTilt.sin
	az := -.148 + .01*lowerCalfTilt.sin - .04*lowerCalfTilt.cos
	if calfCylinder(x, y, z, ax, az, ankleTilt, .0155, .015, padding) {
		return true
	}
	x += .002
	z += .213
	return x*x+y*y+z*z <= (go2SoleRadius+padding)*(go2SoleRadius+padding)
}
