package sitenav

import "testing"

func TestTranslationPastFrontWall(t *testing.T) {
	const margin = .1
	wall := Vertex{.39, .04, .10}
	grid := navigationGrid([]Vertex{wall}, 0).WithUnobservedFloor(Point{})
	departure := grid.TranslationDeparture(Pose{}, margin)
	check := func(g Grid, from, to Point, yaw float64, want bool) {
		t.Helper()
		got, _ := g.CheckEscapeTranslation(from, to, yaw, margin, nil, departure)
		if got != want {
			t.Fatalf("sweep %v to %v, yaw %g: clear=%t, want %t", from, to, yaw, got, want)
		}
	}
	check(grid, Point{}, Point{0, -.7}, 0, true)
	check(grid, Point{}, Point{-.9, 0}, 0, true)
	check(grid, Point{}, Point{.4, 0}, 0, false)
	check(grid, Point{.001, 0}, Point{.001, -.7}, 0, true)
	check(grid, Point{.004, 0}, Point{.004, -.7}, 0, false)
	check(grid, Point{}, Point{0, -.7}, .05, false)
	for _, v := range []Vertex{
		{.36, .04, .1}, // contact at departure
		{.39, .04, .2}, // changed height at the same position
		{.39, -.5, .1}, // new voxel beside the braking path
		{0, -.65, .1},  // directly in the braking path
	} {
		next := navigationGrid([]Vertex{wall, v}, 0).WithUnobservedFloor(Point{})
		check(next, Point{}, Point{0, -.7}, 0, false)
	}
	drop := Cell{X: 0, Y: -6}
	grid.Obstacles[drop] = true
	check(grid, Point{}, Point{0, -.7}, 0, false)
	delete(grid.Obstacles, drop)
	delete(grid.Floor, drop)
	check(grid, Point{}, Point{0, -.7}, 0, false)
	contact := navigationGrid([]Vertex{{.36, .04, .1}}, 0).WithUnobservedFloor(Point{})
	departure = contact.TranslationDeparture(Pose{}, margin)
	check(contact, Point{}, Point{-.9, 0}, 0, false)
}
