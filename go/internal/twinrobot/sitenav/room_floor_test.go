package sitenav

import "testing"

func TestRememberedDropBlocksSupervisedRouteUntilFloorIsMeasured(t *testing.T) {
	var observations Observations
	drop := Cell{X: -4, Y: 1}
	scan := Grid{Floor: map[Cell]bool{{}: true}, Obstacles: map[Cell]bool{drop: true}}
	observations.setGrid(scan)
	partial := Grid{Floor: map[Cell]bool{{}: true}}
	observations.setGrid(partial)
	origin, width, cells := observations.RoomFloorRaster()
	index := (drop.Y-cell(origin).Y)*width + drop.X - cell(origin).X
	if cells[index] != 3 || observations.ManualNavigationGrid().WithUnobservedFloor(Point{}).CheckLocalDestination(center(drop), true) == nil {
		t.Fatal("partial scan lost a measured drop")
	}
	observations.setGrid(Grid{Floor: map[Cell]bool{{}: true, drop: true}})
	if observations.ManualNavigationGrid().CheckLocalDestination(center(drop), false) != nil || cells[index] != 3 {
		t.Fatal("measured floor should clear the drop without mutating the previous snapshot")
	}
	observations.ClearCloud("timing changed")
	_, _, retained := observations.RoomFloorRaster()
	if retained[index] != 1 || len(observations.ManualNavigationGrid().Floor) != 0 {
		t.Fatal("retained map granted clearance without a live scan")
	}
	observations.ResetRoomFloor()
	if _, _, raster := observations.RoomFloorRaster(); len(raster) != 0 {
		t.Fatal("old odometry frame survived reset")
	}
}
