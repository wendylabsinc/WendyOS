package sitenav

import "testing"

func TestDoorwayCorridorCannotDetourAroundBlockedOpening(t *testing.T) {
	g := floorGrid()
	lane := Corridor{From: Point{}, To: Point{2, 0}, HalfWidth: .45}
	if _, err := g.WithCorridor(lane).PlanPose(Point{}, 0, Point{2, 0}); err != nil {
		t.Fatal(err)
	}
	for y := -6; y <= 6; y++ {
		g.Obstacles[Cell{10, y}] = true
	}
	if _, err := g.PlanPose(Point{}, 0, Point{2, 0}); err != nil {
		t.Fatal("ordinary detour fixture", err)
	}
	if _, err := g.WithCorridor(lane).PlanPose(Point{}, 0, Point{2, 0}); err == nil {
		t.Fatal("doorway bypassed blocked opening")
	}
	if !g.Floor[Cell{10, 10}] {
		t.Fatal("corridor mutated source observations")
	}
}
