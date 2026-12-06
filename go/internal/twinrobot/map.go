package twinrobot

import (
	"errors"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

type LocalNavigationMap struct {
	Navigable        bool
	Epoch            uint64
	Origin, Position sitenav.Point
	Resolution, Yaw  float64
	Width            int
	Cells            []byte
	Route            []sitenav.Point `json:",omitempty"`
	ViewpointRoute   []sitenav.Point `json:",omitempty"`
}

func (r *SiteRobot) localNavigationMap() *LocalNavigationMap {
	origin, width, cells := r.observed.RoomFloorRaster()
	m := &LocalNavigationMap{Epoch: r.poseEpoch, Origin: origin, Width: width, Cells: cells,
		Position: r.observed.Pose.Position, Yaw: r.observed.Pose.Yaw, Resolution: sitenav.CellSize}
	if move := r.discoveryMove; move != nil && move.search != nil && move.search.positionSearch {
		m.ViewpointRoute = []sitenav.Point{move.target}
		if move.nextView != nil {
			m.ViewpointRoute = append(m.ViewpointRoute, *move.nextView)
		}
	}
	return m
}

// Keep the vertical transform fixed as Go2 walks between elevations.
func (r *SiteRobot) captureAlignedFloor(now time.Time) {
	r.alignedFloor = nil
	if len(r.observed.Grid.Floor) > 0 && r.observed.Ready(now) == nil {
		z := r.observed.FloorHeight
		r.alignedFloor = &z
	}
}

func (r *SiteRobot) roomHeight(z float64) float64 {
	if r.alignedFloor != nil {
		return r.floorY + z - *r.alignedFloor
	}
	return r.floorY + z - r.observed.FloorHeight
}

// MappingFrame identifies the coordinate system used to register one scan.
type MappingFrame struct {
	Name         string
	Epoch        uint64
	Alignment    sitenav.Alignment
	HeightOffset float64
}

// MappingSample does not renew the operator's motion lease. Returns Y-up room
// points only after alignment and fresh observations. Historical points never
// feed the navigation collision grid.
func (r *SiteRobot) MappingSample() (MappingFrame, uint64, []sitenav.Vertex) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	rampReady := r.observed.Grid.HasRamp() && r.observed.Ready(now) == nil
	if r.closed || r.ctx.Err() != nil || r.frame == "" || (!rampReady && r.observed.SurfaceReady(now) != nil) {
		return MappingFrame{}, 0, nil
	}
	frame := MappingFrame{r.frame, r.poseEpoch, r.alignment, r.roomHeight(0)}
	return frame, uint64(r.observed.CloudReceived.UnixNano()), r.mapPointsLocked(frame.Alignment, frame.HeightOffset)
}

func (r *SiteRobot) mapPointsLocked(alignment sitenav.Alignment, heightOffset float64) []sitenav.Vertex {
	points := make([]sitenav.Vertex, 0, len(r.observed.Surfaces.Surfaces)+len(r.observed.LocalNavigationSamples))
	for _, s := range r.observed.Surfaces.Surfaces {
		p := alignment.ToSite(sitenav.Point{X: s.Position.X, Y: s.Position.Y})
		points = append(points, sitenav.Vertex{X: p.X, Y: s.Position.Z + heightOffset, Z: -p.Y})
	}
	for _, v := range r.observed.LocalNavigationSamples {
		p := alignment.ToSite(sitenav.Point{X: v.X, Y: v.Y})
		points = append(points, sitenav.Vertex{X: p.X, Y: v.Z + heightOffset, Z: -p.Y})
	}
	return points
}

// ReleaseOperator ends control without ending the observation subscription.
// A new operator must obtain a new handle and cannot revive an old order.
func (r *SiteRobot) ReleaseOperator() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commandSequence = ^uint64(0)
	r.heartbeat = time.Time{}
	r.stopLocked()
}

// ResumeOperator keeps the continuous observation stream and its alignment.
// The sequence barrier also rejects late steps from the previous handle's jobs.
func (r *SiteRobot) ResumeOperator(frame string, lastReserved uint64) (uint64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.ctx.Err() != nil || frame == "" || !strings.EqualFold(r.frame, frame) {
		return 0, errors.New("Go2's live room alignment changed. Reopen the map.")
	}
	if r.intentActive || r.moving || r.lookTurn != nil || r.discoveryMove != nil {
		return 0, errors.New("Go2 is busy with another order.")
	}
	if r.commandSequence != ^uint64(0) { // ReleaseOperator fences all orders while detached.
		lastReserved = max(lastReserved, r.commandSequence)
	}
	if lastReserved >= ^uint64(0)-1 {
		return 0, errors.New("robot command sequence exhausted")
	}
	r.commandSequence = lastReserved + 1
	r.localizations = nil
	r.preview = nil
	r.motionRecoveryAllowed = false
	return r.commandSequence, nil
}

// StartRoomFromOdometry requires an explicit empty-room intent. It establishes
// an origin from the current pose without issuing a movement command.
func (r *SiteRobot) StartRoomFromOdometry(sequence uint64, frame string) error {
	return r.Align(sequence, frame, 0, 0, 0, 0)
}

// SurveyScan expresses every view in the odometry frame fixed at the first
// scan. A superseded owner or odometry reset cannot append to the map.
func (o *LocalizationSearchOwner) SurveyScan(after time.Time) (uint64, []sitenav.Vertex, error) {
	r := o.robot
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := o.checkLocked(true); err != nil {
		return 0, nil, err
	}
	if !r.observed.CloudReceived.After(after) || r.observed.Ready(time.Now()) != nil {
		return 0, nil, ErrObservationUnavailable
	}
	if len(r.observed.LocalNavigationSamples)+len(r.observed.Surfaces.Surfaces) == 0 {
		return 0, nil, ErrObservationUnavailable
	}
	if o.surveyOrigin == nil {
		o.surveyOrigin = &sitenav.Alignment{Origin: r.observed.Pose.Position, Rotation: -r.observed.Pose.Yaw}
		o.surveyFloor = r.observed.FloorHeight
	}
	return uint64(r.observed.CloudReceived.UnixNano()), r.mapPointsLocked(*o.surveyOrigin, -o.surveyFloor), nil
}
