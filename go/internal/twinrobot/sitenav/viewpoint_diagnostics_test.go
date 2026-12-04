package sitenav

import "testing"

func TestClearanceRecordsBlockedAndMissingCellsFromSameScan(t *testing.T) {
	grid := Grid{Floor: map[Cell]bool{}, Obstacles: map[Cell]bool{{1, 0}: true}}
	start, end := Point{}, Point{.4, 0}
	var cells ClearanceCells
	ok, gap := grid.CheckTranslationCells(start, end, 0, .10, nil, &cells)
	plain, plainGap := grid.CheckTranslation(start, end, 0, .10, nil)
	if ok || plain != ok || gap == nil || plainGap == nil || *plainGap != *gap || cells.MissingFloor == nil || center(*cells.MissingFloor) != *gap || cells.Occupied == nil || *cells.Occupied != (Cell{1, 0}) {
		t.Fatalf("decision %t gap %v cells %+v", ok, gap, cells)
	}
	var turn ClearanceCells
	if grid.CheckTurnCells(start, 0, 1, .1, &turn) || turn.MissingFloor == nil {
		t.Fatal("missing reason for blocked turn")
	}
	measured := Grid{Floor: map[Cell]bool{{0, 0}: true}, belowFloor: map[Cell]bool{{-1, -1}: true}}
	grid.Floor[Cell{0, 0}] = true
	grid.Floor[Cell{-1, -1}] = true
	view := grid.ViewpointSnapshot(start, .15, measured)
	value := func(x, y int) byte { return view.Rows[y-view.Min.Y][x-view.Min.X] }
	if value(0, 0) != '3' || value(-1, -1) != 'a' || value(1, 0) != '4' {
		t.Fatal(view)
	}
}
