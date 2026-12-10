package sitenav

import (
	"maps"
	"slices"
)

// CloudSnapshot detaches the mutable scan and remembered-floor data used by
// ReceiveCloud. The owner must hold its observation lock while taking this
// snapshot, then may run the unchanged cloud decoder without holding that lock.
// Pose and cloud timestamps retain their original values.
func (o *Observations) CloudSnapshot() Observations {
	snapshot := *o
	snapshot.Grid = cloneCloudGrid(o.Grid)
	snapshot.roomGrid = cloneCloudGrid(o.roomGrid)
	snapshot.roomFloor.cells = maps.Clone(o.roomFloor.cells)
	for c, value := range snapshot.roomFloor.cells {
		value.voxels = slices.Clone(value.voxels)
		snapshot.roomFloor.cells[c] = value
	}
	snapshot.roomFloor.raster = slices.Clone(o.roomFloor.raster)
	snapshot.LocalNavigationSamples = slices.Clone(o.LocalNavigationSamples)
	snapshot.Landmarks = slices.Clone(o.Landmarks)
	snapshot.Surfaces.Surfaces = slices.Clone(o.Surfaces.Surfaces)
	snapshot.Surfaces.Rejected = slices.Clone(o.Surfaces.Rejected)
	snapshot.Joints = slices.Clone(o.Joints)
	return snapshot
}

func cloneCloudGrid(g Grid) Grid {
	g.Floor = maps.Clone(g.Floor)
	g.Obstacles = maps.Clone(g.Obstacles)
	g.terrain = maps.Clone(g.terrain)
	g.voxels = maps.Clone(g.voxels)
	for c, voxels := range g.voxels {
		g.voxels[c] = slices.Clone(voxels)
	}
	g.returnHeights = maps.Clone(g.returnHeights)
	g.dropHeights = maps.Clone(g.dropHeights)
	g.belowFloor = maps.Clone(g.belowFloor)
	return g
}

// CommitCloud transfers a completed snapshot's cloud data. It does not replace
// newer pose, contact, joint or configuration data. The owner must hold its
// observation lock and first validate the snapshot's epoch, input revision and
// current freshness. The snapshot must not be used after the transfer.
func (o *Observations) CommitCloud(snapshot Observations) {
	o.Grid = snapshot.Grid
	o.roomFloor = snapshot.roomFloor
	o.roomGrid = snapshot.roomGrid
	o.gridRevision = snapshot.gridRevision
	o.LocalNavigationSamples = snapshot.LocalNavigationSamples
	o.CloudAt = snapshot.CloudAt
	o.CloudCapture = snapshot.CloudCapture
	o.CloudReceived = snapshot.CloudReceived
	o.UsingArrivalTime = snapshot.UsingArrivalTime
	o.TimingUnavailable = snapshot.TimingUnavailable
	o.Landmarks = snapshot.Landmarks
	o.Surfaces = snapshot.Surfaces
	o.FloorHeight = snapshot.FloorHeight
	o.Fault = snapshot.Fault
	o.FloorFault = snapshot.FloorFault
}
