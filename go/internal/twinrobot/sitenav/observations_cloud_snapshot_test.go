package sitenav

import (
	"reflect"
	"testing"
	"time"
)

func snapshotFloorPoints() []Vertex {
	var points []Vertex
	for x := -20; x <= 20; x++ {
		for y := -20; y <= 20; y++ {
			points = append(points, Vertex{(float64(x) + .5) * .1, (float64(y) + .5) * .1, 0})
		}
	}
	return append(points, Vertex{0, .28, 1.25})
}

func TestCloudSnapshotIsolatesRememberedFloorAndVoxelStorage(t *testing.T) {
	now := time.Now()
	o := Observations{Pose: Pose{Height: .8, Captured: now, Received: now}, Body: BodyEnvelope{HalfLength: .35, HalfWidth: .35, Height: 1.4}}
	if err := o.ReceiveCloud(snapshotFloorPoints(), now, now, now, .05); err != nil {
		t.Fatal(err)
	}
	o.RoomFloorRaster()
	before := o.CloudSnapshot()
	detached := o.CloudSnapshot()
	// Each mutable structure can be changed independently while an older scan
	// remains in use by the controller and its retained room map.
	for c, voxels := range detached.Grid.voxels {
		if len(voxels) > 0 {
			voxels[0].halfSize = .9
			detached.Grid.voxels[c] = voxels
		}
	}
	for c, value := range detached.roomFloor.cells {
		if len(value.voxels) > 0 {
			value.voxels[0].halfSize = .8
		}
		value.kind = 3
		detached.roomFloor.cells[c] = value
	}
	clear(detached.Grid.Floor)
	clear(detached.Grid.Obstacles)
	clear(detached.roomGrid.Floor)
	clear(detached.roomGrid.Obstacles)
	for i := range detached.roomFloor.raster {
		detached.roomFloor.raster[i] = 3
	}
	if !reflect.DeepEqual(o.Grid, before.Grid) || !reflect.DeepEqual(o.roomFloor, before.roomFloor) || !reflect.DeepEqual(o.roomGrid, before.roomGrid) {
		t.Fatal("detached cloud processing can mutate the live grid or remembered floor")
	}
}

func TestCloudCommitPreservesNewOdometryAndMatchesInlineExtraction(t *testing.T) {
	now := time.Now()
	o := Observations{Pose: Pose{Height: .8, Captured: now, Received: now}, Body: BodyEnvelope{HalfLength: .35, HalfWidth: .35, Height: 1.4}}
	points := snapshotFloorPoints()
	if err := o.ReceiveCloud(points, now, now, now, .05); err != nil {
		t.Fatal(err)
	}
	cloudAt := now.Add(20 * time.Millisecond)
	inline, detached := o.CloudSnapshot(), o.CloudSnapshot()
	for _, target := range []*Observations{&inline, &detached} {
		if err := target.ReceiveCloud(points, cloudAt, cloudAt, cloudAt, .05); err != nil {
			t.Fatal(err)
		}
	}
	pose := o.Pose
	pose.Position.X, pose.Captured, pose.Received = .01, now.Add(40*time.Millisecond), now.Add(40*time.Millisecond)
	if err := o.ReceivePose(pose, 1, .5, 1.1, pose.Received); err != nil {
		t.Fatal(err)
	}
	o.PoseFault = "newer pose diagnostic"
	o.Joints, o.JointsAt = []float64{1, 2, 3}, pose.Received
	o.contacts.received = pose.Received
	o.ClockOffset = time.Millisecond
	o.CommitCloud(detached)
	if o.Pose != pose || o.PoseFault != "newer pose diagnostic" || o.JointsAt != pose.Received || o.contacts.received != pose.Received || o.ClockOffset != time.Millisecond || !reflect.DeepEqual(o.Joints, []float64{1, 2, 3}) {
		t.Fatal("cloud commit overwrote newer independent observations or configuration")
	}
	if !reflect.DeepEqual(o.Grid, inline.Grid) || !reflect.DeepEqual(o.roomFloor, inline.roomFloor) || !reflect.DeepEqual(o.Surfaces, inline.Surfaces) || o.LocalizationRevision() != inline.LocalizationRevision() || o.CloudAt != cloudAt || o.FloorFault != inline.FloorFault {
		t.Fatal("detached processing changed the standard cloud result")
	}
	// A rejected packet still invalidates navigation, without erasing the
	// newer pose or making a replay look like fresh geometry.
	replay := o.CloudSnapshot()
	if err := replay.ReceiveCloud(points, cloudAt, pose.Received, pose.Received, .05); err == nil {
		t.Fatal("accepted replayed cloud")
	}
	o.CommitCloud(replay)
	if !o.CloudAt.IsZero() || o.Fault == "" || o.Pose != pose || o.CloudCapture != inline.CloudCapture {
		t.Fatal("replay commit lost its fault or changed pose/high-water state")
	}
}
