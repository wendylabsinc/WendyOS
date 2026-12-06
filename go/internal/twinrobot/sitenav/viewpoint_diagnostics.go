package sitenav

import "fmt"

// ClearanceCells identifies evidence encountered by the actual swept-body check.
// Coordinates are 10 cm grid cells in the robot's odometry frame.
type ClearanceCells struct {
	MissingFloor           *Cell   `json:"missingFloor,omitempty"`
	Occupied               *Cell   `json:"occupied,omitempty"`
	HeightAboveFloorMetres float64 `json:"heightAboveFloorMetres,omitempty"`
}

func (e *ClearanceCells) recordObstacle(c Cell, height float64) {
	if e != nil {
		e.Occupied, e.HeightAboveFloorMetres = &c, height
	}
}

// HeightMessage describes the measured return in the blocking footprint.
func (e ClearanceCells) HeightMessage() string {
	if e.HeightAboveFloorMetres > 0 {
		return fmt.Sprintf(" LiDAR measured a return %.0f cm above the floor.", 100*e.HeightAboveFloorMetres)
	}
	if e.HeightAboveFloorMetres < 0 {
		return fmt.Sprintf(" LiDAR measured a surface %.0f cm below the floor.", -100*e.HeightAboveFloorMetres)
	}
	return ""
}

// ViewpointGrid retains the part of the decision-time scan covering the evaluated
// turns, translations, stopping distance and body envelope. Rows start at Min,
// ordered by increasing Y, then X. Each character encodes bit 0 measured floor,
// bit 1 planner-allowed floor, bit 2 occupied, and bit 3 lower-only return.
type ViewpointGrid struct {
	Min      Cell              `json:"minCell"`
	CellSize float64           `json:"cellSizeMetres"`
	Rows     []string          `json:"rows"`
	Voxels   []HazardFootprint `json:"raisedVoxels,omitempty"`
}

func (g Grid) ViewpointSnapshot(at Point, radius float64, measured Grid) ViewpointGrid {
	lo, hi := cell(Point{at.X - radius, at.Y - radius}), cell(Point{at.X + radius, at.Y + radius})
	out := ViewpointGrid{Min: lo, CellSize: CellSize}
	seen := map[obstacleVoxel]bool{}
	for y := lo.Y; y <= hi.Y; y++ {
		row := make([]byte, hi.X-lo.X+1)
		for x := lo.X; x <= hi.X; x++ {
			k := Cell{x, y}
			n := 0
			if measured.Floor[k] {
				n |= 1
			}
			if g.Floor[k] {
				n |= 2
			}
			if g.Obstacles[k] {
				n |= 4
			}
			if measured.belowFloor[k] {
				n |= 8
			}
			row[x-lo.X] = "0123456789abcdef"[n]
			for _, v := range g.voxels[k] {
				if !seen[v] {
					seen[v] = true
					out.Voxels = append(out.Voxels, g.raisedFootprint(v))
				}
			}
		}
		out.Rows = append(out.Rows, string(row))
	}
	return out
}
