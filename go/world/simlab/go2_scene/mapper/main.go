// Command mapper adapts a stream of levelled virtual Go2 sweeps to Wendy's
// planar SLAM. Its only inputs are time, dead reckoning and measured ranges.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"time"

	"github.com/wendylabsinc/wendy/go/world/internal/spatial"
	"github.com/wendylabsinc/wendy/go/world/internal/spatial/cslam"
	"github.com/wendylabsinc/wendy/go/world/internal/spatial/geom"
	"github.com/wendylabsinc/wendy/go/world/internal/spatial/grid"
)

type sweep struct {
	TimeNS int64     `json:"time_ns"`
	Odom   []float64 `json:"odom_xy_yaw"`
	Ranges []float64 `json:"ranges_m"`
}

type keyframe struct {
	TimeNS int64      `json:"time_ns"`
	Pose   [3]float64 `json:"xy_yaw"`
}

type surveyMap struct {
	Frame     string     `json:"frame"`
	Keyframes []keyframe `json:"keyframes"`
	CellSize  float64    `json:"cell_size_m"`
	Free      [][2]int32 `json:"free_xy"`
	Occupied  [][2]int32 `json:"occupied_xy"`
}

func reconstruct(in io.Reader, out io.Writer) error {
	// The room's tight turns and closely spaced furniture need sub-metre keyframes.
	m, err := cslam.New(cslam.Config{KeyframeDistance: .16, KeyframeAngle: .14, SubmapKeyframes: 12, LoopMinKeyframes: 12})
	if err != nil {
		return err
	}
	// Both the levelled sweep and the supplied odometry refer to the lidar origin.
	err = m.SetCalibration(spatial.Calibration{
		Device: "go2", Sensor: "lidar", Kind: spatial.KindLidar2D,
		Parent: spatial.ParentDeviceBase, ParentDevice: "go2",
		SensorToParent: geom.Pose3FromPose2(geom.Pose2{}, 0),
		Revision:       "1", Method: "levelled-lidar", State: spatial.CalibrationValid, ResidualUnit: "m",
	})
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(in)
	decoder.DisallowUnknownFields()
	previous := int64(-1)
	usable := false
	for {
		var s sweep
		if err := decoder.Decode(&s); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
		if len(s.Odom) != 3 || s.TimeNS <= previous || len(s.Ranges) != 360 {
			return fmt.Errorf("invalid survey sample at %d ns", s.TimeNS)
		}
		previous = s.TimeNS
		h := spatial.Header{Device: "go2", Sensor: "odom", Time: time.Unix(0, s.TimeNS).UTC()}
		if err := m.Ingest(spatial.Odometry{Header: h, Pose: geom.Pose2FromROS(s.Odom[0], s.Odom[1], s.Odom[2]),
			Noise: spatial.OdometryNoise{TransPerMetre: .06, YawPerMetre: .03, YawPerRadian: .03}}); err != nil {
			return err
		}
		h.Sensor = "lidar"
		scan := spatial.ScanFromROS(h, -math.Pi, 2*math.Pi/360, .10, 12, .01, s.Ranges)
		if len(scan.Points()) < 3 {
			continue
		}
		if err := m.Ingest(scan); err != nil {
			return err
		}
		usable = true
	}
	if !usable {
		return errors.New("survey contains no usable scans")
	}
	sol, err := m.Solve()
	if err != nil {
		return err
	}
	if len(sol.Robots) != 1 || len(sol.Robots[0].Keyframes) == 0 {
		return errors.New("survey contains no usable scans")
	}
	g, err := sol.Grid("ground", grid.DefaultConfig())
	if err != nil {
		return err
	}
	result := surveyMap{Frame: "first keyframe lidar, level, X forward Y left Z up", CellSize: g.CellSize(),
		Free: make([][2]int32, 0), Occupied: make([][2]int32, 0)}
	for i, pose := range sol.Robots[0].Trajectory() {
		result.Keyframes = append(result.Keyframes, keyframe{sol.Robots[0].Keyframes[i].Time.UnixNano(), [3]float64{pose.X, -pose.Z, -pose.Yaw}})
	}
	g.Each(func(c grid.Cell, _ float64) bool {
		// Reflect the cell interval as well as its centre when changing handedness.
		cell := [2]int32{c.IX, -1 - c.IZ}
		switch g.State(c) {
		case grid.Free:
			result.Free = append(result.Free, cell)
		case grid.Occupied:
			result.Occupied = append(result.Occupied, cell)
		}
		return true
	})
	return json.NewEncoder(out).Encode(result)
}

func main() {
	if err := reconstruct(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
