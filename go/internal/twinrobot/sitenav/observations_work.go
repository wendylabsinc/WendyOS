package sitenav

import (
	"errors"
	"time"
)

// CloudWork holds a decoded, leg-filtered map and its acquisition pose. Only
// Extract runs outside the observation lock. The old grid and its proof stay
// paired until the replacement grid is complete. A newer pose can invalidate
// either proof, and a pending map can never renew an old grid's deadline.
type CloudWork struct {
	points     []Vertex
	resolution float64
	packet     Observations
	grid       Grid
	window     arrivalWindow
	superseded bool
}

// PrepareCloud consumes the wire record in order, before accepting later
// odometry. There is one map being processed and at most one waiting map.
// Retain the high-water marks and fingerprints of replaced waiting maps,
// but never count them as processed observations.
func (o *Observations) PrepareCloud(raw []byte, binary bool, received, now time.Time, active, waiting *CloudWork) (*CloudWork, error) {
	w := &CloudWork{}
	p := &w.packet
	p.Pose, p.ClockOffset, p.Body = o.Pose, o.ClockOffset, o.Body
	p.Joints, p.JointsAt = o.Joints, o.JointsAt
	p.AllowArrivalTime, p.TrackSupervisedArrival = o.AllowArrivalTime, o.TrackSupervisedArrival
	p.CloudCapture, p.CloudReceived, p.arrival = o.CloudCapture, o.CloudReceived, o.arrival
	if active != nil {
		p.CloudCapture, p.CloudReceived, p.arrival.window = active.packet.CloudCapture, active.packet.CloudReceived, active.window
	}
	if waiting != nil {
		p.CloudCapture, p.CloudReceived = waiting.packet.CloudCapture, waiting.packet.CloudReceived
	}
	err := p.receive(CloudTopic, raw, binary, received, now, w)
	p.Joints = nil
	o.arrival.next, o.arrival.seen = p.arrival.next, p.arrival.seen
	if err != nil {
		o.CloudReceived, o.CloudCapture = p.CloudReceived, p.CloudCapture
		o.rejectCloud(err)
		return nil, err
	}
	w.window = p.arrival.window
	timingChanged := p.UsingArrivalTime != o.UsingArrivalTime || p.TimingUnavailable != o.TimingUnavailable
	if timingChanged {
		// In particular, an exact-time grid must cease authorizing movement
		// immediately when the next packet reports only a rounded clock.
		o.CloudAt = time.Time{}
	}
	if active != nil && (active.packet.UsingArrivalTime != p.UsingArrivalTime || active.packet.TimingUnavailable != p.TimingUnavailable) {
		active.superseded = true
	}
	if timingChanged || p.UsingArrivalTime && w.window.pending.IsZero() {
		// A change of timing or a rejected bracket also fences a route using
		// the previous grid while its replacement is computed.
		o.arrival.reset()
		if active != nil && (active.superseded || w.window.pending.IsZero()) {
			active.window = arrivalWindow{}
		}
	}
	return w, nil
}

// AdvancePose uses the actual receipt time of each ordered pose. Never
// replay the last pose at the time the extraction worker finishes.
func (w *CloudWork) AdvancePose(o *Observations, now time.Time) {
	if w == nil || !w.packet.UsingArrivalTime {
		return
	}
	if o.PoseFault != "" {
		w.window = arrivalWindow{}
		return
	}
	w.window.pose(o.Pose, now)
}

func (w *CloudWork) Extract() {
	w.grid = w.packet.extractGrid(w.points, w.resolution)
}

func (o *Observations) rejectCloud(err error) {
	o.arrival.reset()
	o.CloudAt = time.Time{}
	o.Fault = err.Error()
}

// PublishCloud commits only scan-derived state. Newer joints, poses and
// any operator/epoch changes belong to the controller, never to the worker.
func (o *Observations) PublishCloud(w *CloudWork, now time.Time) error {
	p := &w.packet
	if w.superseded || p.ClockOffset != o.ClockOffset || p.AllowArrivalTime != o.AllowArrivalTime || p.TrackSupervisedArrival != o.TrackSupervisedArrival || p.Body != o.Body ||
		!p.CloudReceived.After(o.CloudReceived) || p.CloudCapture < o.CloudCapture {
		err := errors.New("Go2 scan was superseded.")
		o.rejectCloud(err)
		return err
	}
	o.CloudCapture, o.CloudReceived = p.CloudCapture, p.CloudReceived
	if !Fresh(p.CloudReceived, now) || !Fresh(p.CloudAt, now) || !Fresh(o.Pose.Received, now) || !Fresh(o.Pose.Captured, now) {
		o.rejectCloud(ErrDelayedObservation)
		return ErrDelayedObservation
	}
	o.UsingArrivalTime, o.TimingUnavailable = p.UsingArrivalTime, p.TimingUnavailable
	o.CloudAt, o.Fault, o.FloorFault = p.CloudAt, "", p.FloorFault
	o.LocalNavigationSamples, o.Landmarks, o.Surfaces = p.LocalNavigationSamples, p.Landmarks, p.Surfaces
	o.arrival.window = w.window
	if o.FloorFault != "" {
		o.arrival.reset()
	} else {
		o.FloorHeight = p.FloorHeight
	}
	o.publishGrid(w.grid, w.points)
	return nil
}
