package sitenav

import (
	"maps"
	"math"
)

// The occupied-voxel stream has no observation for an omitted column. Keep
// the last positive classification in odometry coordinates until it is revised.
type roomFloorCell struct {
	kind       byte // same classes as FloorRaster
	ground     float64
	levelFloor bool
	voxels     []obstacleVoxel
}

type roomFloor struct {
	cells                 map[Cell]roomFloorCell
	low, high             Cell
	rasterLow, rasterHigh Cell
	raster                []byte // immutable once returned in a snapshot
}

func (m *roomFloor) record(c Cell, observation roomFloorCell) {
	if m.cells == nil {
		m.cells = make(map[Cell]roomFloorCell)
		m.low, m.high = c, c
	}
	old := m.cells[c]
	if old.kind != observation.kind {
		m.raster = nil
		m.low = Cell{min(m.low.X, c.X), min(m.low.Y, c.Y)}
		m.high = Cell{max(m.high.X, c.X), max(m.high.Y, c.Y)}
	}
	m.cells[c] = observation
}

func (m *roomFloor) observe(g Grid) {
	for c, floor := range g.Floor {
		if floor && !g.Obstacles[c] {
			height, _ := g.MeasuredHeight(center(c))
			m.record(c, roomFloorCell{kind: 1, ground: height, levelFloor: !g.HasRamp()})
		}
	}
	for c, blocked := range g.Obstacles {
		if blocked {
			height := g.floorHeight
			if z, ok := g.terrain.height(center(c)); ok {
				height = z
			}
			kind := byte(2)
			if len(g.voxels[c]) == 0 {
				kind = 3
			}
			m.record(c, roomFloorCell{kind: kind, ground: height, levelFloor: !g.HasRamp() && g.Floor[c], voxels: g.voxels[c]})
		}
	}
}

// Keep map transport bounded even on long walks. All cells stay in memory
// when the visible window moves; ordinary rooms fit in a single raster.
func (m *roomFloor) image(position Point) (Point, int, []byte) {
	limit := func(low, high, at int) (int, int) {
		const span = 512
		if high-low+1 <= span {
			return low, high
		}
		low = max(low, min(at-span/2, high-span+1))
		return low, low + span - 1
	}
	at := cell(position)
	var lo, hi Cell
	lo.X, hi.X = limit(m.low.X, m.high.X, at.X)
	lo.Y, hi.Y = limit(m.low.Y, m.high.Y, at.Y)
	width := hi.X - lo.X + 1
	if m.raster == nil || lo != m.rasterLow || hi != m.rasterHigh {
		pixels := make([]byte, width*(hi.Y-lo.Y+1))
		for y := lo.Y; y <= hi.Y; y++ {
			row := pixels[(y-lo.Y)*width:]
			for x := lo.X; x <= hi.X; x++ {
				row[x-lo.X] = m.cells[Cell{x, y}].kind
			}
		}
		m.rasterLow, m.rasterHigh, m.raster = lo, hi, pixels
	}
	return Point{float64(lo.X) * CellSize, float64(lo.Y) * CellSize}, width, m.raster
}

// Fill gaps in the operator's planning grid using the measured voxel footprint.
// Historical floor cannot establish ramp continuity or override a lower return.
func (m *roomFloor) planningGrid(live Grid, at Point) Grid {
	if len(live.Floor) == 0 {
		return live
	}
	merged := live
	var copiedFloor, copiedObstacles bool
	add := func(c Cell, saved roomFloorCell) {
		if saved.kind == 0 || live.Floor[c] || live.Obstacles[c] {
			return
		}
		ground := live.floorHeight
		if z, ok := live.terrain.height(center(c)); ok {
			ground = z
		}
		if math.Abs(saved.ground-ground) > maxFloorBump {
			return
		}
		if saved.levelFloor && !live.HasRamp() && !live.belowFloor[c] {
			if !copiedFloor {
				merged.Floor = maps.Clone(live.Floor)
				copiedFloor = true
			}
			merged.Floor[c] = true
		}
		if saved.kind != 1 {
			if !copiedObstacles {
				merged.Obstacles = maps.Clone(live.Obstacles)
				merged.voxels = maps.Clone(live.voxels)
				if merged.Obstacles == nil {
					merged.Obstacles = map[Cell]bool{}
				}
				if merged.voxels == nil {
					merged.voxels = map[Cell][]obstacleVoxel{}
				}
				copiedObstacles = true
			}
			merged.Obstacles[c] = true
			merged.voxels[c] = saved.voxels
		}
	}
	// Only the cells reachable by the bounded planner (plus braking and body
	// clearance) are needed, independently of the extent of the room map.
	const reach = MaxDistance + 2
	lo := cell(Point{at.X - reach, at.Y - reach})
	hi := cell(Point{at.X + reach, at.Y + reach})
	lo.X, lo.Y = max(lo.X, m.low.X), max(lo.Y, m.low.Y)
	hi.X, hi.Y = min(hi.X, m.high.X), min(hi.Y, m.high.Y)
	for y := lo.Y; y <= hi.Y; y++ {
		for x := lo.X; x <= hi.X; x++ {
			c := Cell{x, y}
			add(c, m.cells[c])
		}
	}
	return merged
}

func (o *Observations) RoomFloorRaster() (Point, int, []byte) {
	if len(o.roomFloor.cells) == 0 {
		return o.Grid.FloorRaster()
	}
	return o.roomFloor.image(o.Pose.Position)
}

func (o *Observations) ManualNavigationGrid() Grid {
	if o.roomGrid.Floor == nil {
		return o.Grid
	}
	return o.roomGrid
}

// Explicit reset retains the current scan as the starting observation.
func (o *Observations) ResetRoomFloor() {
	o.roomFloor = roomFloor{}
	o.roomFloor.observe(o.Grid)
	o.roomGrid = Grid{}
}
