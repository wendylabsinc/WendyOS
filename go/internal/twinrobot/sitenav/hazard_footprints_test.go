package sitenav

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

func TestHazardFootprintsMatchCollisionGeometry(t *testing.T) {
	g := navigationGrid([]Vertex{{.1, .1, .2}, {.1, .1, .3}, {1, 1, 2}, {2, 2, 0}}, 0)
	g.Obstacles[Cell{-2, -3}] = true
	hazards := g.HazardFootprints()
	if len(hazards) != 2 {
		t.Fatalf("expected one deduplicated voxel and one full cell, got %+v", hazards)
	}
	if hazards[0].Position.Distance(Point{-.15, -.25}) > 1e-9 || !hazards[0].Drop || hazards[0].Size != CellSize {
		t.Fatalf("drop footprint: %+v", hazards[0])
	}
	if hazards[1] != (HazardFootprint{Position: Point{.1, .1}, Size: .05, HeightAboveFloorMetres: .3}) {
		t.Fatalf("voxel was inflated, lost or duplicated: %+v", hazards[1])
	}
	for i := 0; i < 10; i++ {
		if !reflect.DeepEqual(hazards, g.WithUnobservedFloor(Point{}).HazardFootprints()) {
			t.Fatal("ordering or supervised policy changed measured hazards")
		}
	}
}

func TestClearanceReportsHeightRelativeToLocalFloor(t *testing.T) {
	p := Point{.025, .025}
	// The voxel width is identical for the two returns. Only the higher one
	// blocks the robot, measured relative to the local ramp at its cell.
	terrain := rampSurface{{0, 0}: {z: .2, dx: .05}}
	floor, _ := terrain.height(center(cell(p)))
	g := terrainGrid([]Vertex{{p.X, p.Y, floor + .05}, {p.X, p.Y, floor + .18}}, 0, StandingHeight, .05, terrain)
	d := g.ViewpointSnapshot(p, .4, g)
	if len(d.Voxels) != 1 || math.Abs(d.Voxels[0].HeightAboveFloorMetres-.18) > 1e-9 || d.Voxels[0].Size != .05 {
		t.Fatalf("wrong raised hazard: %+v", d.Voxels)
	}
	err := g.PoseClearanceError(p, 0, "Go2")
	if err == nil || !strings.Contains(err.Error(), "18 cm above the floor") {
		t.Fatal("wrong clearance reason", err)
	}
	var evidence ClearanceCells
	g.CheckTranslationCells(p, Point{p.X + .3, p.Y}, 0, 0, nil, &evidence)
	if evidence.Occupied == nil || math.Abs(evidence.HeightAboveFloorMetres-.18) > 1e-9 {
		t.Fatalf("missing blocker height: %+v", evidence)
	}
}

func TestMeasuredDropReportsDepth(t *testing.T) {
	g := navigationGrid([]Vertex{{0, 0, -.2}, {.1, 0, -.2}, {0, .1, -.2}, {.1, .1, -.2}}, 0)
	err := g.PoseClearanceError(Point{}, 0, "Go2")
	if err == nil || !strings.Contains(err.Error(), "20 cm below the floor") {
		t.Fatal("missing drop depth", err)
	}
	for _, h := range g.HazardFootprints() {
		if !h.Drop || h.HeightAboveFloorMetres != -.2 {
			t.Errorf("wrong drop: %+v", h)
		}
	}
}
