package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

type searchInput struct {
	Type       string                            `json:"type"`
	Room       *room                             `json:"room"`
	Explore    *bool                             `json:"explore"`
	DeferStart bool                              `json:"defer_start"`
	Profile    twinrobot.ObservationRobotProfile `json:"profile"`
	Points     [][3]float64                      `json:"points"`
	PointsF32  []byte                            `json:"points_f32"`
	Odom       [3]float64                        `json:"odom"`
	Height     float64                           `json:"height"`
	Up         float64                           `json:"up"`
	Stamp      float64                           `json:"stamp"`
	Neutral    bool                              `json:"neutral"`
	ID         uint64                            `json:"id"`
	Error      string                            `json:"error"`
}

func searchPoints(q searchInput) ([]sitenav.Vertex, error) {
	if q.PointsF32 != nil {
		if q.Points != nil || len(q.PointsF32) == 0 || len(q.PointsF32)%12 != 0 || len(q.PointsF32)/12 > 500000 {
			return nil, errors.New("Invalid packed LiDAR observation.")
		}
		points := make([]sitenav.Vertex, len(q.PointsF32)/12)
		for i := range points {
			p := q.PointsF32[i*12:]
			points[i] = sitenav.Vertex{
				X: float64(math.Float32frombits(binary.LittleEndian.Uint32(p))),
				Y: float64(math.Float32frombits(binary.LittleEndian.Uint32(p[4:]))),
				Z: float64(math.Float32frombits(binary.LittleEndian.Uint32(p[8:]))),
			}
		}
		return points, nil
	}
	if len(q.Points) == 0 || len(q.Points) > 500000 {
		return nil, errors.New("Invalid LiDAR point count.")
	}
	points := make([]sitenav.Vertex, len(q.Points))
	for i, p := range q.Points {
		points[i] = sitenav.Vertex{X: p[0], Y: p[1], Z: p[2]}
	}
	return points, nil
}

func searchGeometry(r room, explore bool) twinrobot.SiteFusionRequest {
	architecture, furniture := roomTriangles(r)
	flatten := func(mesh []sitenav.Triangle) []float64 {
		out := make([]float64, 0, len(mesh)*9)
		for _, triangle := range mesh {
			for _, p := range triangle {
				out = append(out, p.X, p.Y, p.Z)
			}
		}
		return out
	}
	return twinrobot.SiteFusionRequest{Explore: explore, Frame: "g1-simulation/room", Architecture: flatten(architecture), Furniture: flatten(furniture)}
}

func runSearch() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	encoder := json.NewEncoder(os.Stdout)
	var outputMu sync.Mutex
	emit := func(v any) {
		outputMu.Lock()
		defer outputMu.Unlock()
		if err := encoder.Encode(v); err != nil {
			cancel()
		}
	}
	var ackMu sync.Mutex
	acks := map[uint64]chan string{}
	var nextCommand uint64
	command := func(commandCtx context.Context, c twinrobot.ObservationMotionCommand) error {
		ackMu.Lock()
		nextCommand++
		id := nextCommand
		ack := make(chan string, 1)
		acks[id] = ack
		ackMu.Unlock()
		defer func() { ackMu.Lock(); delete(acks, id); ackMu.Unlock() }()
		emit(struct {
			Type string `json:"type"`
			ID   uint64 `json:"id"`
			twinrobot.ObservationMotionCommand
		}{"command", id, c})
		select {
		case message := <-ack:
			if message != "" {
				return errors.New(message)
			}
			return nil
		case <-commandCtx.Done():
			return commandCtx.Err()
		}
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 65536), 32<<20)
	if !scanner.Scan() {
		return
	}
	var init searchInput
	if err := json.Unmarshal(scanner.Bytes(), &init); err != nil || init.Type != "init" || init.Room == nil {
		emit(map[string]any{"type": "error", "error": "Send a room and explicit robot profile before starting search."})
		return
	}
	robot, err := twinrobot.NewObservationRobot(ctx, init.Profile, command)
	if err != nil {
		emit(map[string]any{"type": "error", "error": err.Error()})
		return
	}
	defer robot.Close()
	explore := true
	if init.Explore != nil {
		explore = *init.Explore
	}
	prepared := &preparedSearch{ctx: ctx, robot: robot, input: searchGeometry(*init.Room, explore)}
	if !init.DeferStart {
		if err := prepared.start(); err != nil {
			emit(map[string]any{"type": "error", "error": err.Error()})
			return
		}
	}
	defer prepared.stop()
	stopRequests := make(chan struct{})
	var stopOnce sync.Once
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-stopRequests:
			prepared.stop()
		}
	}()
	observations := make(chan searchInput, 1)
	odometry := make(chan searchInput, 128)
	heartbeats := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case q := <-odometry:
				stamp := time.Unix(0, int64(q.Stamp*1e9))
				pose := sitenav.Pose{Position: sitenav.Point{X: q.Odom[0], Y: q.Odom[1]}, Yaw: q.Odom[2], Height: q.Height, Received: time.Now(), Captured: stamp}
				_ = robot.ReceiveOdometry(pose, q.Up)
			}
		}
	}()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-heartbeats:
				robot.Snapshot()
			}
		}
	}()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case q := <-observations:
				points, err := searchPoints(q)
				if err != nil {
					emit(map[string]any{"type": "error", "error": err.Error()})
					cancel()
					return
				}
				stamp := time.Unix(0, int64(q.Stamp*1e9))
				pose := sitenav.Pose{Position: sitenav.Point{X: q.Odom[0], Y: q.Odom[1]}, Yaw: q.Odom[2], Height: q.Height, Received: stamp, Captured: stamp}
				// Temporary sensor unavailability is reported by the standard
				// controller and search job; it is not a process failure.
				if q.Type == "cloud" {
					_ = robot.ReceiveCloud(points, stamp, time.Now())
				} else {
					_ = robot.ReceiveObservation(pose, q.Up, points)
				}
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				search, stopped := prepared.current()
				if search == nil {
					readiness := robot.SearchReadiness()
					if stopped {
						readiness.MatchingReady = false
						readiness.Turn, readiness.FullScan, readiness.Discovery = false, false, false
						readiness.Reason = "Search was stopped."
					}
					emit(map[string]any{"type": "readiness", "readiness": readiness,
						"observed_at": float64(readiness.PoseCapturedUnixNanos) / 1e9})
					continue
				}
				status, state := search.Status(), robot.Status()
				var report twinrobot.SiteFusionReport
				_ = json.Unmarshal(status.Report, &report)
				confident := status.State == "complete" && len(report.Candidates) > 0
				out := map[string]any{"type": "status", "search": status, "robot": state,
					"profile": init.Profile, "declared_confident": confident,
					"finished":    status.State == "complete" || status.State == "failed",
					"observed_at": float64(state.PoseCapturedUnixNanos) / 1e9}
				if confident {
					p := report.Candidates[0]
					out["estimate"] = []float64{p.X, -p.Z, math.Remainder(p.Yaw, 2*math.Pi)}
					out["observed_at"] = float64(report.PoseCapturedUnixNanos) / 1e9
					out["declared_at"] = float64(report.DeclaredUnixNanos) / 1e9
				}
				emit(out)
			}
		}
	}()
	emit(map[string]any{"type": "ready", "profile": init.Profile})
	for scanner.Scan() {
		var q searchInput
		if err := json.Unmarshal(scanner.Bytes(), &q); err != nil {
			emit(map[string]any{"type": "error", "error": err.Error()})
			return
		}
		switch q.Type {
		case "start":
			if err := prepared.start(); err != nil {
				emit(map[string]any{"type": "error", "error": err.Error()})
				return
			}
		case "ack":
			ackMu.Lock()
			if ack, found := acks[q.ID]; found {
				select {
				case ack <- q.Error:
				default:
				}
			}
			ackMu.Unlock()
		case "heartbeat":
			select {
			case heartbeats <- struct{}{}:
			default:
			}
		case "odometry":
			if !init.Profile.G1Tracking {
				emit(map[string]any{"type": "error", "error": "Separate odometry requires the explicit G1 tracking capability."})
				return
			}
			select {
			case odometry <- q:
			default:
				emit(map[string]any{"type": "error", "error": "Native odometry queue overflowed; localization stopped."})
				return
			}
		case "observation", "cloud":
			if q.Type == "cloud" && !init.Profile.G1Tracking {
				emit(map[string]any{"type": "error", "error": "Cloud transport does not match the selected robot capability."})
				return
			}
			select {
			case <-observations:
			default:
			}
			select {
			case observations <- q:
			default:
			}
		case "stop":
			// Keep the input reader available to receive the STOP acknowledgement.
			prepared.revoke()
			stopOnce.Do(func() { close(stopRequests) })
		default:
			emit(map[string]any{"type": "error", "error": "Unsupported search transport message."})
			return
		}
		if ctx.Err() != nil {
			return
		}
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
}
