// Transport adapter for the unchanged WendyOS twin surface registration and tracker.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

type box struct {
	Category   string `json:"category"`
	X, Y, Z, A float64
	Size       [3]float64 `json:"size"`
}
type room struct {
	Boxes  []box           `json:"boxes"`
	Floors [][3][2]float64 `json:"floors"`
}
type request struct {
	Room       *room        `json:"room"`
	Points     [][3]float64 `json:"points"`
	Odom       [3]float64   `json:"odom"`
	Floor      *float64     `json:"floor"`
	ClearFloor [][2]float64 `json:"clear_floor"`
	Stamp      float64      `json:"stamp"`
}
type response struct {
	Ready          bool                    `json:"ready,omitempty"`
	Confident      bool                    `json:"confident"`
	Estimate       []float64               `json:"estimate,omitempty"`
	Tracking       *sitenav.TrackingResult `json:"tracking,omitempty"`
	Accepted       int                     `json:"accepted"`
	Rejected       int                     `json:"rejected"`
	Error          string                  `json:"error,omitempty"`
	Duration       float64                 `json:"match_wall_s,omitempty"`
	Implementation string                  `json:"implementation"`
}

// The simulator uses x/y ground coordinates and z up. Twin meshes use x/-z
// ground coordinates and y up, while sensor observations remain z up.
func roomTriangles(r room) ([]sitenav.Triangle, []sitenav.Triangle) {
	var architecture, furniture []sitenav.Triangle
	for _, floor := range r.Floors {
		var triangle sitenav.Triangle
		for i, p := range floor {
			triangle[i] = sitenav.Vertex{X: p[0], Y: 0, Z: -p[1]}
		}
		architecture = append(architecture, triangle)
	}
	faces := [][3]int{{0, 1, 5}, {0, 5, 4}, {1, 2, 6}, {1, 6, 5}, {2, 3, 7}, {2, 7, 6}, {3, 0, 4}, {3, 4, 7}, {0, 2, 1}, {0, 3, 2}, {4, 5, 6}, {4, 6, 7}}
	for _, b := range r.Boxes {
		var vertices [8]sitenav.Vertex
		corners := [4][2]float64{{-1, -1}, {1, -1}, {1, 1}, {-1, 1}}
		s, c := math.Sincos(b.A)
		for i := range vertices {
			p := corners[i%4]
			x, y := p[0]*b.Size[0], p[1]*b.Size[1]
			z := b.Z - b.Size[2]
			if i >= 4 {
				z = b.Z + b.Size[2]
			}
			vertices[i] = sitenav.Vertex{X: b.X + c*x - s*y, Y: z, Z: -(b.Y + s*x + c*y)}
		}
		for _, face := range faces {
			triangle := sitenav.Triangle{vertices[face[0]], vertices[face[1]], vertices[face[2]]}
			if b.Category == "Wall" || b.Category == "Door" || b.Category == "Window" {
				architecture = append(architecture, triangle)
			} else {
				furniture = append(furniture, triangle)
			}
		}
	}
	return architecture, furniture
}

func roomModel(r room) (sitenav.LayeredRoom, error) {
	architecture, furniture := roomTriangles(r)
	return sitenav.NewLayeredRoom(architecture, furniture)
}

func match(model sitenav.LayeredRoom, tracker *sitenav.PoseTracker, q request) response {
	result := response{Implementation: "wendyos-twin-sitenav"}
	if q.Floor == nil || math.IsNaN(*q.Floor) || math.IsInf(*q.Floor, 0) {
		result.Error = "Waiting for a measured floor height"
		return result
	}
	now := time.Now()
	stamp := time.Unix(0, int64(q.Stamp*1e9))
	if !sitenav.Fresh(stamp, now) {
		result.Error = "Waiting for fresh sensor observations"
		return result
	}
	points := make([]sitenav.Vertex, len(q.Points))
	for i, p := range q.Points {
		points[i] = sitenav.Vertex{X: p[0], Y: p[1], Z: p[2]}
	}
	clear := make([]sitenav.Point, len(q.ClearFloor))
	for i, p := range q.ClearFloor {
		clear[i] = sitenav.Point{X: p[0], Y: p[1]}
	}
	pose := sitenav.Pose{Position: sitenav.Point{X: q.Odom[0], Y: q.Odom[1]}, Yaw: q.Odom[2], Received: stamp, Captured: stamp}
	cloud := sitenav.ExtractSurfaces(points, *q.Floor)
	result.Accepted = len(cloud.Surfaces)
	result.Rejected = len(cloud.Rejected)
	input := sitenav.RegistrationInput{Cloud: cloud, Pose: pose, ClearFloor: clear}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fits, err := sitenav.RegisterSurfaces(ctx, model, input)
	result.Duration = time.Since(now).Seconds()
	if err != nil {
		result.Error = err.Error()
		return result
	}
	tracked := tracker.Update(pose, cloud, fits, time.Now())
	result.Tracking = &tracked
	result.Confident = tracked.Selected >= 0
	if result.Confident {
		fit := tracked.Fits[tracked.Selected].Pose
		result.Estimate = []float64{fit.Position.X, fit.Position.Y, math.Remainder(q.Odom[2]+fit.Rotation, 2*math.Pi)}
	}
	return result
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--search" {
		runSearch()
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	encoder := json.NewEncoder(os.Stdout)
	var model sitenav.LayeredRoom
	var tracker sitenav.PoseTracker
	ready := false
	for scanner.Scan() {
		var q request
		result := response{Implementation: "wendyos-twin-sitenav"}
		if err := json.Unmarshal(scanner.Bytes(), &q); err != nil {
			result.Error = err.Error()
		} else if q.Room != nil {
			candidate, err := roomModel(*q.Room)
			if err != nil {
				result.Error = err.Error()
			} else {
				model = candidate
				tracker = sitenav.PoseTracker{}
				ready = true
				result.Ready = true
			}
		} else if !ready {
			result.Error = "Send room geometry before observations"
		} else {
			result = match(model, &tracker, q)
		}
		if err := encoder.Encode(result); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
