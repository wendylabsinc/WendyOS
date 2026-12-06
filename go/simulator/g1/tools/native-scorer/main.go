// native-scorer replays independent synthetic snapshots through Wendy's actual
// surface extraction, global registration and conservative pose tracker.
// It has no device, transport or motion interface.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

type transform struct {
	Position [3]float64 `json:"position_m"`
	Rotation [9]float64 `json:"rotation_row_major"`
}

type geom struct {
	Name      string       `json:"name"`
	Type      string       `json:"type"`
	Size      [3]float64   `json:"size_m"`
	Transform transform    `json:"world_from_geom"`
	Vertices  [][3]float64 `json:"vertices_m,omitempty"`
	Faces     [][3]int     `json:"faces,omitempty"`
}

type geometry struct {
	Frame string `json:"frame"`
	Units string `json:"units"`
	Up    string `json:"up"`
	Geoms []geom `json:"geoms"`
}

type searchBounds struct {
	Min [2]float64 `json:"min"`
	Max [2]float64 `json:"max"`
}

func (b searchBounds) validate() error {
	for i := range b.Min {
		if !finite(b.Min[i]) || !finite(b.Max[i]) || b.Max[i]-b.Min[i] < .1 || math.Abs(b.Min[i]) > 1000 || math.Abs(b.Max[i]) > 1000 {
			return errors.New("search bounds must be finite metre coordinates with positive extent")
		}
	}
	return nil
}

type request struct {
	ID           string        `json:"id,omitempty"`
	Geometry     *geometry     `json:"geometry,omitempty"`
	SearchBounds *searchBounds `json:"search_bounds,omitempty"`
	Points       [][3]float64  `json:"points,omitempty"`
	LidarToBody  *transform    `json:"lidar_to_body,omitempty"`
	Floor        *float64      `json:"floor_relative,omitempty"`
	TimeoutMS    int           `json:"timeout_ms,omitempty"`
}

type response struct {
	ID                string        `json:"id,omitempty"`
	Implementation    string        `json:"implementation"`
	ReplayClock       string        `json:"replay_clock,omitempty"`
	Ready             bool          `json:"ready,omitempty"`
	SearchBounds      *searchBounds `json:"search_bounds,omitempty"`
	Confident         bool          `json:"confident"`
	EstimateBest      []float64     `json:"estimate_best,omitempty"`
	EstimateConfident []float64     `json:"estimate_confident,omitempty"`
	BestValid         bool          `json:"best_valid"`
	BestCost          *float64      `json:"best_cost,omitempty"`
	BestRejection     string        `json:"best_rejection,omitempty"`
	Accepted          int           `json:"accepted"`
	Rejected          int           `json:"rejected"`
	Fits              int           `json:"fits"`
	Elapsed           float64       `json:"elapsed_s"`
	Reason            string        `json:"reason,omitempty"`
	Error             string        `json:"error,omitempty"`
}

func finite(value float64) bool { return !math.IsNaN(value) && !math.IsInf(value, 0) }

func (t transform) validate() error {
	for _, value := range t.Position {
		if !finite(value) || math.Abs(value) > 1000 {
			return errors.New("invalid transform position")
		}
	}
	for _, value := range t.Rotation {
		if !finite(value) {
			return errors.New("invalid transform rotation")
		}
	}
	for a := 0; a < 3; a++ {
		for b := 0; b < 3; b++ {
			dot := 0.
			for k := 0; k < 3; k++ {
				dot += t.Rotation[k*3+a] * t.Rotation[k*3+b]
			}
			want := 0.
			if a == b {
				want = 1
			}
			if math.Abs(dot-want) > 1e-5 {
				return errors.New("rotation must be orthonormal")
			}
		}
	}
	r := t.Rotation
	determinant := r[0]*(r[4]*r[8]-r[5]*r[7]) - r[1]*(r[3]*r[8]-r[5]*r[6]) + r[2]*(r[3]*r[7]-r[4]*r[6])
	if math.Abs(determinant-1) > 1e-5 {
		return errors.New("rotation must preserve handedness")
	}
	return nil
}

func (t transform) point(p [3]float64) [3]float64 {
	var result [3]float64
	for i := range result {
		result[i] = t.Position[i] + t.Rotation[i*3]*p[0] + t.Rotation[i*3+1]*p[1] + t.Rotation[i*3+2]*p[2]
	}
	return result
}

// MuJoCo world is x/y ground, z up; native mesh is x/-z ground, y up.
func nativeVertex(p [3]float64) sitenav.Vertex { return sitenav.Vertex{X: p[0], Y: p[2], Z: -p[1]} }

func triangles(g geom) ([]sitenav.Triangle, error) {
	if err := g.Transform.validate(); err != nil {
		return nil, err
	}
	for _, n := range g.Size {
		if !finite(n) || n < 0 || n > 1000 {
			return nil, errors.New("invalid geometry size")
		}
	}
	var vertices [][3]float64
	var faces [][3]int
	switch g.Type {
	case "plane":
		if g.Size[0] <= 0 || g.Size[1] <= 0 {
			return nil, errors.New("native map needs a finite floor extent")
		}
		vertices = [][3]float64{{-g.Size[0], -g.Size[1], 0}, {g.Size[0], -g.Size[1], 0}, {g.Size[0], g.Size[1], 0}, {-g.Size[0], g.Size[1], 0}}
		faces = [][3]int{{0, 1, 2}, {0, 2, 3}}
	case "box":
		for _, n := range g.Size {
			if n <= 0 {
				return nil, errors.New("box half extents must be positive")
			}
		}
		for _, z := range []float64{-g.Size[2], g.Size[2]} {
			for _, xy := range [][2]float64{{-1, -1}, {1, -1}, {1, 1}, {-1, 1}} {
				vertices = append(vertices, [3]float64{xy[0] * g.Size[0], xy[1] * g.Size[1], z})
			}
		}
		faces = [][3]int{{0, 1, 5}, {0, 5, 4}, {1, 2, 6}, {1, 6, 5}, {2, 3, 7}, {2, 7, 6}, {3, 0, 4}, {3, 4, 7}, {0, 2, 1}, {0, 3, 2}, {4, 5, 6}, {4, 6, 7}}
	case "cylinder":
		// MuJoCo size is radius, half-height. Cylinders are an explicit
		// 32-sided map approximation, never an inflated bounding box.
		if g.Size[0] <= 0 || g.Size[1] <= 0 {
			return nil, errors.New("cylinder radius/half height must be positive")
		}
		const sides = 32
		for _, z := range []float64{-g.Size[1], g.Size[1]} {
			for i := 0; i < sides; i++ {
				a := float64(i) * 2 * math.Pi / sides
				vertices = append(vertices, [3]float64{g.Size[0] * math.Cos(a), g.Size[0] * math.Sin(a), z})
			}
		}
		vertices = append(vertices, [3]float64{0, 0, -g.Size[1]}, [3]float64{0, 0, g.Size[1]})
		for i := 0; i < sides; i++ {
			j := (i + 1) % sides
			faces = append(faces, [3]int{i, j, j + sides}, [3]int{i, j + sides, i + sides}, [3]int{2 * sides, j, i}, [3]int{2*sides + 1, i + sides, j + sides})
		}
	case "mesh":
		if len(g.Vertices) > 200000 || len(g.Faces) > 200000 {
			return nil, errors.New("mesh exceeds offline map budget")
		}
		vertices, faces = append([][3]float64(nil), g.Vertices...), g.Faces
	default:
		return nil, fmt.Errorf("unsupported geometry primitive %q", g.Type)
	}
	for i, p := range vertices {
		for _, v := range p {
			if !finite(v) || math.Abs(v) > 1000 {
				return nil, errors.New("invalid mesh coordinates")
			}
		}
		vertices[i] = g.Transform.point(p)
	}
	result := make([]sitenav.Triangle, 0, len(faces))
	for _, face := range faces {
		var triangle sitenav.Triangle
		for i, index := range face {
			if index < 0 || index >= len(vertices) {
				return nil, errors.New("invalid mesh face index")
			}
			triangle[i] = nativeVertex(vertices[index])
		}
		result = append(result, triangle)
	}
	return result, nil
}

// clipFloor limits the prior search region by clipping only horizontal faces at
// floor height. This includes wall bottoms, which otherwise expand RoomMap's
// floor extent. Vertical walls and furniture remain unchanged. Mesh coordinates
// are x/y-up/z, so the second horizontal coordinate is -z.
func clipFloor(mesh []sitenav.Triangle, floor float64, bounds searchBounds) []sitenav.Triangle {
	var result []sitenav.Triangle
	for _, tri := range mesh {
		a, b := tri[1], tri[2]
		a.X, a.Y, a.Z = a.X-tri[0].X, a.Y-tri[0].Y, a.Z-tri[0].Z
		b.X, b.Y, b.Z = b.X-tri[0].X, b.Y-tri[0].Y, b.Z-tri[0].Z
		nx, ny, nz := a.Y*b.Z-a.Z*b.Y, a.Z*b.X-a.X*b.Z, a.X*b.Y-a.Y*b.X
		area := math.Sqrt(nx*nx + ny*ny + nz*nz)
		y := (tri[0].Y + tri[1].Y + tri[2].Y) / 3
		if area == 0 || math.Abs(ny)/area <= .98 || math.Abs(y-floor) >= .06 {
			result = append(result, tri)
			continue
		}
		polygon := append([]sitenav.Vertex(nil), tri[:]...)
		for axis := 0; axis < 2; axis++ {
			coordinate := func(p sitenav.Vertex) float64 {
				if axis == 0 {
					return p.X
				}
				return -p.Z
			}
			for edge := 0; edge < 2; edge++ {
				limit, sign := bounds.Min[axis], 1.
				if edge == 1 {
					limit, sign = bounds.Max[axis], -1
				}
				var clipped []sitenav.Vertex
				for i, p := range polygon {
					q := polygon[(i+1)%len(polygon)]
					pd, qd := sign*(coordinate(p)-limit), sign*(coordinate(q)-limit)
					if pd >= 0 {
						clipped = append(clipped, p)
					}
					if (pd >= 0) != (qd >= 0) {
						t := pd / (pd - qd)
						intersection := sitenav.Vertex{X: p.X + t*(q.X-p.X), Y: p.Y + t*(q.Y-p.Y), Z: p.Z + t*(q.Z-p.Z)}
						if axis == 0 {
							intersection.X = limit
						} else {
							intersection.Z = -limit
						}
						clipped = append(clipped, intersection)
					}
				}
				polygon = clipped
			}
		}
		for i := 1; i+1 < len(polygon); i++ {
			result = append(result, sitenav.Triangle{polygon[0], polygon[i], polygon[i+1]})
		}
	}
	return result
}

func roomModel(g geometry, bounds *searchBounds) (sitenav.LayeredRoom, error) {
	if g.Frame != "simulation_world" || g.Units != "metres" || g.Up != "Z" || len(g.Geoms) > 1000 {
		return sitenav.LayeredRoom{}, errors.New("expected bounded simulation_world geometry in metres, Z up")
	}
	var architecture, furniture []sitenav.Triangle
	for _, primitive := range g.Geoms {
		mesh, err := triangles(primitive)
		if err != nil {
			return sitenav.LayeredRoom{}, fmt.Errorf("%s: %w", primitive.Name, err)
		}
		name := strings.ToLower(primitive.Name)
		if primitive.Type == "plane" || (primitive.Type == "box" && name == "floor") || strings.Contains(name, "wall") || name == "east" || name == "west" || name == "north" || name == "south" {
			architecture = append(architecture, mesh...)
		} else {
			furniture = append(furniture, mesh...)
		}
	}
	model, err := sitenav.NewLayeredRoom(architecture, furniture)
	if err != nil {
		return model, err
	}
	if bounds != nil {
		if err := bounds.validate(); err != nil {
			return sitenav.LayeredRoom{}, err
		}
		// Only Base governs the search positions. Rebuilding the height-layer
		// maps from clipped floors would also truncate their distance fields
		// and discard valid wall evidence beyond the search region.
		base, err := sitenav.RoomFromMesh(clipFloor(architecture, model.Base.FloorY, *bounds))
		if err != nil {
			return sitenav.LayeredRoom{}, err
		}
		model.Base = base
	}
	return model, nil
}

func initialResponse(id string) response {
	return response{ID: id, Implementation: "wendyos-sitenav-offline-snapshot"}
}

func match(model sitenav.LayeredRoom, q request) response {
	r := initialResponse(q.ID)
	started := time.Now()
	if q.Floor == nil || !finite(*q.Floor) || math.Abs(*q.Floor) > 10 || len(q.Points) == 0 || len(q.Points) > 50000 {
		r.Error = "require finite floor_relative and 1..50000 sensor-frame points"
		return r
	}
	extrinsic := transform{Position: [3]float64{.1, 0, .1}, Rotation: [9]float64{1, 0, 0, 0, 1, 0, 0, 0, 1}}
	if q.LidarToBody != nil {
		extrinsic = *q.LidarToBody
	}
	if err := extrinsic.validate(); err != nil {
		r.Error = err.Error()
		return r
	}
	points := make([]sitenav.Vertex, len(q.Points))
	for i, p := range q.Points {
		for _, v := range p {
			if !finite(v) || math.Abs(v) > 100 {
				r.Error = "invalid sensor point"
				return r
			}
		}
		p = extrinsic.point(p)
		points[i] = sitenav.Vertex{X: p[0], Y: p[1], Z: p[2]}
	}
	timeout := q.TimeoutMS
	if timeout == 0 {
		timeout = 1000
	}
	if timeout < 1 || timeout > 5000 {
		r.Error = "timeout_ms must be 1..5000"
		return r
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Millisecond)
	defer cancel()
	// This is an offline independent snapshot. Rebase freshness to replay time,
	// and never provide global XY/yaw or preserve another observation's tracker.
	stamp := time.Now()
	pose := sitenav.Pose{Received: stamp, Captured: stamp}
	cloud := sitenav.ExtractSurfaces(points, *q.Floor)
	r.Accepted, r.Rejected = len(cloud.Surfaces), len(cloud.Rejected)
	r.ReplayClock = "rebased_to_replay_time; original acquisition time is not inferred"
	fits, err := sitenav.RegisterSurfaces(ctx, model, sitenav.RegistrationInput{Cloud: cloud, Pose: pose})
	r.Elapsed = time.Since(started).Seconds()
	if err != nil {
		r.Error = err.Error()
		return r
	}
	r.Fits = len(fits)
	if len(fits) > 0 {
		best := fits[0]
		r.EstimateBest = []float64{best.Pose.Position.X, best.Pose.Position.Y, math.Remainder(best.Pose.Rotation, 2*math.Pi)}
		r.BestValid, r.BestCost, r.BestRejection = best.Valid, &best.Cost, best.Rejection
	}
	var tracker sitenav.PoseTracker
	tracked := tracker.Update(pose, cloud, fits, time.Now())
	r.Reason = tracked.Message
	r.Confident = tracked.Selected >= 0
	if r.Confident {
		best := tracked.Fits[tracked.Selected].Pose
		r.EstimateConfident = []float64{best.Position.X, best.Position.Y, math.Remainder(best.Rotation, 2*math.Pi)}
	}
	return r
}

func serve(input io.Reader, output io.Writer) error {
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 65536), 32*1024*1024)
	encoder := json.NewEncoder(output)
	var model sitenav.LayeredRoom
	ready := false
	for scanner.Scan() {
		var q request
		r := initialResponse("")
		decoder := json.NewDecoder(bytes.NewReader(scanner.Bytes()))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&q); err != nil {
			r.Error = err.Error()
		} else {
			r.ID = q.ID
			if q.Geometry != nil {
				candidate, err := roomModel(*q.Geometry, q.SearchBounds)
				if err != nil {
					ready = false
					r.Error = err.Error()
				} else {
					model, ready, r.Ready = candidate, true, true
					r.SearchBounds = q.SearchBounds
				}
			} else if q.SearchBounds != nil {
				r.Error = "search_bounds applies only during geometry initialization"
			} else if !ready {
				r.Error = "send geometry before observations"
			} else {
				r = match(model, q)
			}
		}
		if err := encoder.Encode(r); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func main() {
	if err := serve(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
