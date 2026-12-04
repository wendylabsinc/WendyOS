package sitenav

import (
	"errors"
	"math"
	"slices"
)

// ChairVolume is an upright, unpadded RoomPlan box in the metric site frame.
// Yaw follows the robot convention, from site +X toward site -Z.
type ChairVolume struct {
	X          float64 `json:"x"`
	Z          float64 `json:"z"`
	Yaw        float64 `json:"yaw"`
	HalfLength float64 `json:"halfLength"`
	HalfWidth  float64 `json:"halfWidth"`
	Bottom     float64 `json:"bottom"`
	Top        float64 `json:"top"`
}

// WithChairs attaches placement constraints to a copy of the shared mesh.
func (m LayeredRoom) WithChairs(chairs []ChairVolume) (LayeredRoom, error) {
	if len(chairs) > 512 {
		return LayeredRoom{}, errors.New("Too many chair volumes in room geometry.")
	}
	for _, b := range chairs {
		if !finite(b.X) || !finite(b.Z) || !finite(b.Yaw) || !finite(b.Bottom) || !finite(b.Top) ||
			!finite(b.HalfLength) || !finite(b.HalfWidth) || b.HalfLength <= 0 || b.HalfWidth <= 0 || b.Bottom >= b.Top ||
			max(math.Abs(b.X), math.Abs(b.Z), math.Abs(b.Bottom), math.Abs(b.Top), b.HalfLength, b.HalfWidth) > 1000 {
			return LayeredRoom{}, errors.New("Invalid chair volume in room geometry.")
		}
	}
	m.chairs = slices.Clone(chairs)
	return m, nil
}

func (m *LayeredRoom) overlapsChair(center Point, yaw, height float64) bool {
	// Unitree go2_description base collision box, in metres.
	const length, width, halfHeight = .3762 / 2, .0935 / 2, .114 / 2
	for _, b := range m.chairs {
		dx, dy := center.X-b.X, center.Y+b.Z
		reach := b.HalfLength + b.HalfWidth + length + width
		if height+halfHeight <= b.Bottom || height-halfHeight >= b.Top || math.Abs(dx) >= reach || math.Abs(dy) >= reach {
			continue
		}
		// Test the two chair axes and the two torso axes. A positive gap on
		// any axis permits the pose, including alongside a diagonal chair.
		s, c := math.Sincos(b.Yaw)
		x, y := c*dx+s*dy, -s*dx+c*dy
		s, c = math.Sincos(yaw - b.Yaw)
		ac, as := math.Abs(c), math.Abs(s)
		if math.Abs(x) < b.HalfLength+length*ac+width*as &&
			math.Abs(y) < b.HalfWidth+length*as+width*ac &&
			math.Abs(c*x+s*y) < length+b.HalfLength*ac+b.HalfWidth*as &&
			math.Abs(-s*x+c*y) < width+b.HalfLength*as+b.HalfWidth*ac {
			return true
		}
	}
	return false
}
