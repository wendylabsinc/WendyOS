package sitenav

import (
	"errors"
	"math"
	"time"
)

// ReceivePose accepts timestamped odometry from a typed transport. It applies
// the same timing, attitude and continuity gates as the Go2 wire decoder; the
// supported base-height interval belongs to the explicitly selected robot.
func (o *Observations) ReceivePose(p Pose, up, minHeight, maxHeight float64, now time.Time) (err error) {
	defer func() {
		if err != nil {
			o.PoseFault = err.Error()
		} else {
			o.PoseFault = ""
		}
	}()
	if !Fresh(p.Received, now) {
		return ErrDelayedObservation
	}
	if !Fresh(p.Captured, now) {
		return ErrStalePoseCapture
	}
	if p.Captured.Equal(o.Pose.Captured) {
		return ErrDuplicatePose
	}
	if !o.Pose.Captured.IsZero() && p.Captured.Before(o.Pose.Captured) {
		return errors.New("Robot odometry restarted. Start a new localization session.")
	}
	if !p.Position.Valid() || !finite(p.Height) || !finite(p.Yaw) ||
		!finite(minHeight) || !finite(maxHeight) || minHeight <= 0 || maxHeight < minHeight ||
		p.Height < minHeight || p.Height > maxHeight {
		return errors.New("Robot base height is outside the configured standing interval.")
	}
	if !finite(up) || up < .90 || up > 1.000001 {
		return errors.New("Robot is tilted. Movement stopped.")
	}
	if !o.Pose.Received.IsZero() {
		dt := p.Received.Sub(o.Pose.Received).Seconds()
		if dt <= 0 || p.Position.Distance(o.Pose.Position) > .15+1.2*dt ||
			math.Abs(math.Remainder(p.Yaw-o.Pose.Yaw, 2*math.Pi)) > .2+1.5*dt {
			return errors.New("Robot pose jumped. Start a new localization session.")
		}
	}
	o.Pose = p
	return nil
}

// ReceiveCloud accepts measured points in the same Z-up odometry frame as
// Pose. The original floor and obstacle extraction remains authoritative.
func (o *Observations) ReceiveCloud(points []Vertex, captured, received, now time.Time, resolution float64) (err error) {
	defer func() {
		if err != nil {
			o.CloudAt = time.Time{}
			o.Fault = err.Error()
		}
	}()
	if !Fresh(received, now) || !Fresh(captured, now) || !Fresh(o.Pose.Received, now) || !Fresh(o.Pose.Captured, now) {
		return errors.New("LiDAR needs fresh capture timestamps and odometry.")
	}
	capture := float64(captured.UnixNano()) / 1e9
	if capture <= o.CloudCapture || math.Abs(captured.Sub(o.Pose.Captured).Seconds()) > .2 {
		return errors.New("LiDAR and odometry are repeated or out of sync.")
	}
	if len(points) == 0 || len(points) > 500000 || !finite(resolution) || resolution < .02 || resolution > .10 {
		return errors.New("Unsupported LiDAR point count or resolution.")
	}
	nearby := make([]Vertex, 0, len(points))
	for _, v := range points {
		if !finite(v.X) || !finite(v.Y) || !finite(v.Z) || math.Abs(v.X) > 10000 || math.Abs(v.Y) > 10000 || math.Abs(v.Z) > 10000 {
			return errors.New("Invalid LiDAR point.")
		}
		if (Point{v.X, v.Y}).Distance(o.Pose.Position) <= 10 {
			nearby = append(nearby, v)
		}
	}
	o.acceptCloud(nearby, capture, received, captured, false, resolution)
	return nil
}
