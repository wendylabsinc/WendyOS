package main

import (
	"bytes"
	"encoding/json"
	"math"
	"reflect"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

var identity = [9]float64{1, 0, 0, 0, 1, 0, 0, 0, 1}

func fixtureGeometry() geometry {
	g := geometry{Frame: "simulation_world", Units: "metres", Up: "Z"}
	add := func(name, typ string, position, size [3]float64) {
		g.Geoms = append(g.Geoms, geom{Name: name, Type: typ, Size: size,
			Transform: transform{Position: position, Rotation: identity}})
	}
	add("floor", "plane", [3]float64{}, [3]float64{4, 3, .1})
	add("east_wall", "box", [3]float64{4, 0, 1.5}, [3]float64{.1, 3, 1.5})
	add("west_wall", "box", [3]float64{-4, 0, 1.5}, [3]float64{.1, 3, 1.5})
	add("north_wall", "box", [3]float64{0, 3, 1.5}, [3]float64{4, .1, 1.5})
	add("south_wall", "box", [3]float64{0, -3, 1.5}, [3]float64{4, .1, 1.5})
	add("partition_wall", "box", [3]float64{1.5, 1.8, 1.5}, [3]float64{.1, .6, 1.5})
	return g
}

func fixtureCloud() ([][3]float64, [3]float64) {
	truth := [3]float64{-1, .5, .4}
	c, s := math.Cos(truth[2]), math.Sin(truth[2])
	var points [][3]float64
	add := func(x, y, z float64) {
		dx, dy := x-truth[0], y-truth[1]
		points = append(points, [3]float64{c*dx + s*dy - .1, -s*dx + c*dy, z - 1.1})
	}
	for z := .1; z < 1.6; z += .1 {
		for x := -3.8; x < 3.9; x += .1 {
			add(x, -2.9, z)
			add(x, 2.9, z)
		}
		for y := -2.8; y < 2.9; y += .1 {
			add(-3.9, y, z)
			add(3.9, y, z)
		}
		for y := 1.2; y < 2.4; y += .1 {
			add(1.4, y, z)
		}
	}
	return points, truth
}

func TestCoordinateTransformAndCylinderSize(t *testing.T) {
	g := geom{Name: "test", Type: "cylinder", Size: [3]float64{.033, .061, 0}, Transform: transform{Position: [3]float64{2, 1, .81}, Rotation: identity}}
	mesh, err := triangles(g)
	if err != nil {
		t.Fatal(err)
	}
	minY, maxY := math.Inf(1), math.Inf(-1)
	for _, tri := range mesh {
		for _, p := range tri {
			minY = math.Min(minY, p.Y)
			maxY = math.Max(maxY, p.Y)
		}
	}
	if len(mesh) != 128 || math.Abs(minY-.749) > 1e-8 || math.Abs(maxY-.871) > 1e-8 {
		t.Fatalf("wrong cylindrical map: %d %f %f", len(mesh), minY, maxY)
	}
	top := nativeVertex([3]float64{2, 3, 4})
	if top.X != 2 || top.Y != 4 || top.Z != -3 {
		t.Fatal("incorrect simulator-to-mesh axes")
	}
}

func TestActualSurfaceRegistration(t *testing.T) {
	model, err := roomModel(fixtureGeometry(), &searchBounds{Min: [2]float64{-3, -2}, Max: [2]float64{3, 2}})
	if err != nil {
		t.Fatal(err)
	}
	points, truth := fixtureCloud()
	floor := -1.
	r := match(model, request{ID: "fixture", Points: points, Floor: &floor, TimeoutMS: 2000})
	if len(r.Error) != 0 || r.Accepted < 24 || len(r.EstimateBest) != 3 {
		t.Fatalf("registration failed: %+v", r)
	}
	position := math.Hypot(r.EstimateBest[0]-truth[0], r.EstimateBest[1]-truth[1])
	yaw := math.Abs(math.Remainder(r.EstimateBest[2]-truth[2], 2*math.Pi))
	if position > .3 || yaw > .18 {
		t.Fatalf("wrong transform: %+v; truth %v", r, truth)
	}
	if r.ReplayClock == "" {
		t.Fatal("replay clock was not declared")
	}
}

func TestImportedFloorBoxSupportsRegistration(t *testing.T) {
	g := fixtureGeometry()
	// ImportedScene renders the floor as a five-centimetre slab whose top is
	// world z=0. Its floor face must support interior search positions.
	g.Geoms[0].Type = "box"
	g.Geoms[0].Size[2] = .025
	g.Geoms[0].Transform.Position[2] = -.025
	model, err := roomModel(g, &searchBounds{Min: [2]float64{-3, -2}, Max: [2]float64{3, 2}})
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(model.Base.FloorY) > 1e-8 {
		t.Fatalf("imported floor top was not selected: %f", model.Base.FloorY)
	}
	points, truth := fixtureCloud()
	floor := -1.
	r := match(model, request{Points: points, Floor: &floor, TimeoutMS: 2000})
	if len(r.Error) != 0 || len(r.EstimateBest) != 3 {
		t.Fatalf("imported floor registration failed: %+v", r)
	}
	if math.Hypot(r.EstimateBest[0]-truth[0], r.EstimateBest[1]-truth[1]) > .3 ||
		math.Abs(math.Remainder(r.EstimateBest[2]-truth[2], 2*math.Pi)) > .18 {
		t.Fatalf("wrong imported-floor transform: %+v; truth %v", r, truth)
	}
}

func TestSearchBoundsClipFloorButPreserveWalls(t *testing.T) {
	floor, err := triangles(geom{Type: "plane", Size: [3]float64{6, 6, .1}, Transform: transform{Rotation: identity}})
	if err != nil {
		t.Fatal(err)
	}
	wall := sitenav.Triangle{{X: 4, Y: 0, Z: -4}, {X: 4, Y: 3, Z: -4}, {X: 4, Y: 3, Z: 4}}
	bounds := searchBounds{Min: [2]float64{-2, -1}, Max: [2]float64{3, 2}}
	mesh := clipFloor(append(floor, wall), 0, bounds)
	area := 0.
	for _, tri := range mesh[:len(mesh)-1] {
		for _, v := range tri {
			if v.X < bounds.Min[0] || v.X > bounds.Max[0] || -v.Z < bounds.Min[1] || -v.Z > bounds.Max[1] || v.Y != 0 {
				t.Fatalf("floor escaped known search bounds: %+v", v)
			}
		}
		area += math.Abs((tri[1].X-tri[0].X)*(tri[2].Z-tri[0].Z)-(tri[1].Z-tri[0].Z)*(tri[2].X-tri[0].X)) / 2
	}
	if math.Abs(area-15) > 1e-8 || !reflect.DeepEqual(mesh[len(mesh)-1], wall) {
		t.Fatalf("wrong clipped floor area or changed wall: %f", area)
	}
	if _, err := roomModel(fixtureGeometry(), &searchBounds{}); err == nil {
		t.Fatal("empty search bounds accepted")
	}
}

func TestMalformedAndEmptySnapshotAreRefused(t *testing.T) {
	var input, output bytes.Buffer
	encoder := json.NewEncoder(&input)
	g := fixtureGeometry()
	encoder.Encode(request{Geometry: &g})
	encoder.Encode(request{})
	input.WriteString("{\"truth\":[1,2,3]}\n")
	if err := serve(&input, &output); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(&output)
	var ready, empty, truth response
	decoder.Decode(&ready)
	decoder.Decode(&empty)
	decoder.Decode(&truth)
	if !ready.Ready || len(empty.Error) == 0 || len(truth.Error) == 0 {
		t.Fatal("invalid input accepted")
	}
}
