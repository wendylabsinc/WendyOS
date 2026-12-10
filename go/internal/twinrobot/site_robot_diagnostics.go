package twinrobot

import (
	"context"
	"encoding/json"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"math"
	"os"
	"path/filepath"
	"time"
)

// The most recently rejected packet is historical diagnostic evidence, not
// current readiness. Ages use the same clock-adjusted timestamps as the guards;
// missing timestamps remain null, and negative ages expose future clock skew.
type SiteObservationFault struct {
	At            time.Time `json:"at"`
	Topic         string    `json:"topic"`
	Error         string    `json:"error"`
	ClockOffsetMS float64   `json:"clockOffsetMS"`
	GatewayAgeMS  float64   `json:"gatewayAgeMS"`
	PoseAgeMS     *float64  `json:"poseAgeMS"`
	CaptureAgeMS  *float64  `json:"captureAgeMS"`
}

func observationAgeMS(stamp, now time.Time) *float64 {
	if stamp.IsZero() {
		return nil
	}
	age := now.Sub(stamp).Seconds() * 1000
	return &age
}

func copyObservationAge(age *float64) *float64 {
	if age == nil {
		return nil
	}
	copy := *age
	return &copy
}

// Opt-in, local-only replay of one bounded localization attempt. This contains
// room geometry, so it is disabled unless explicitly enabled for diagnosis.
func (r *SiteRobot) recordLocalizationEvidence(request SiteFusionRequest, input sitenav.RegistrationInput, report SiteFusionReport, now time.Time) {
	if os.Getenv("WENDY_LOCALIZATION_DIAGNOSTICS") != "1" || now.Sub(r.lastLocalizationLog) < 5*time.Second {
		return
	}
	r.lastLocalizationLog = now
	data, err := json.Marshal(struct {
		At      time.Time
		Request SiteFusionRequest
		Input   sitenav.RegistrationInput
		Report  SiteFusionReport
	}{now, request, input, report})
	if err != nil {
		return
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return
	}
	dir = filepath.Join(dir, "Wendy")
	if os.MkdirAll(dir, 0700) != nil {
		return
	}
	path := filepath.Join(dir, "go2-localization-evidence.json")
	if os.WriteFile(path+".tmp", data, 0600) == nil {
		_ = os.Rename(path+".tmp", path)
	}
}

// Keep the latest rejection locally for device support. No raw sensor data,
// robot identifier or authentication data is recorded. Limit disk writes to
// one per second even when a broken stream rejects every packet.
func (r *SiteRobot) recordObservationFault(topic string, err error, received, now time.Time) {
	r.latestObservationFault = &SiteObservationFault{
		At: now, Topic: topic, Error: err.Error(),
		ClockOffsetMS: r.observed.ClockOffset.Seconds() * 1000,
		GatewayAgeMS:  now.Sub(received).Seconds() * 1000,
		PoseAgeMS:     observationAgeMS(r.observed.Pose.Received, now),
		CaptureAgeMS:  observationAgeMS(r.observed.Pose.Captured, now),
	}
	if now.Sub(r.lastObservationLog) < time.Second {
		return
	}
	r.lastObservationLog = now
	dir, e := os.UserCacheDir()
	if e != nil {
		return
	}
	data, e := json.Marshal(r.latestObservationFault)
	if e != nil {
		return
	}
	dir = filepath.Join(dir, "Wendy")
	if os.MkdirAll(dir, 0700) != nil {
		return
	}
	path := filepath.Join(dir, "go2-observation-fault.json")
	if os.WriteFile(path+".tmp", data, 0600) == nil {
		_ = os.Rename(path+".tmp", path)
	}
}

type siteRouteRequest struct {
	At                         time.Time
	Pose                       sitenav.Pose
	Alignment                  sitenav.Alignment
	SiteTarget, OdometryTarget sitenav.Point // SiteTarget uses X, -Z.
	Route                      []sitenav.Point
	Move                       bool
}

type siteNavigationCommand struct {
	At           time.Time
	Pose         sitenav.Pose
	Forward, Yaw float64
	Lateral      float64 `json:",omitempty"`
}

// Keep one bounded local scan around the body to explain false turn blockers.
// This does not initiate movement or change the observed collision grid.
func (r *SiteRobot) recordNavigationEvidence(now time.Time) {
	if now.Sub(r.lastNavigationLog) < time.Second {
		return
	}
	r.lastNavigationLog = now
	p := r.observed.Pose
	type cellEvidence struct {
		X, Y           float64
		Floor, Blocked bool
	}
	var cells []cellEvidence
	for y := -10; y <= 10; y++ {
		for x := -10; x <= 10; x++ {
			c := sitenav.Cell{X: int(math.Floor(p.Position.X/sitenav.CellSize)) + x, Y: int(math.Floor(p.Position.Y/sitenav.CellSize)) + y}
			if r.observed.Grid.Floor[c] || r.observed.Grid.Obstacles[c] {
				cells = append(cells, cellEvidence{(float64(c.X) + .5) * sitenav.CellSize, (float64(c.Y) + .5) * sitenav.CellSize, r.observed.Grid.Floor[c], r.observed.Grid.Obstacles[c]})
			}
		}
	}
	data, err := json.Marshal(struct {
		At                   time.Time
		Pose                 sitenav.Pose
		FloorHeight          float64
		AllowUnobservedFloor bool
		Cells                []cellEvidence
		Samples              []sitenav.Vertex
		LastRouteRequest     *siteRouteRequest
		Commands             []siteNavigationCommand
		Moving               bool
		Message              string
	}{now, p, r.observed.FloorHeight, r.allowUnobservedFloor, cells, r.observed.LocalNavigationSamples, r.lastRouteRequest, r.navigationCommands, r.moving, r.message})
	if err != nil {
		return
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return
	}
	dir = filepath.Join(dir, "Wendy")
	if os.MkdirAll(dir, 0700) != nil {
		return
	}
	path := filepath.Join(dir, "go2-navigation-evidence.json")
	if os.WriteFile(path+".tmp", data, 0600) == nil {
		_ = os.Rename(path+".tmp", path)
	}
}

func (r *SiteRobot) recordedCommand(ctx context.Context, req *pb.UnitreeCommandRequest, opts ...grpc.CallOption) (*pb.UnitreeCommandResponse, error) {
	start := time.Now()
	response, err := r.client.Command(ctx, req, opts...)
	if r.capture != nil {
		result := "acknowledged"
		if err != nil {
			result = err.Error()
		}
		r.capture.Event(r.serial, "command", map[string]any{
			"sentAt": start, "command": req.Command.String(), "commandId": int32(req.Command),
			"forward": req.Forward, "lateral": req.Lateral, "yaw": req.Yaw,
			"obstacleAvoidanceEnabled": req.ObstacleAvoidanceEnabled, "result": result,
		})
	}
	return response, err
}

// Sample after the watchdog step, without polling or renewing an operator lease.
func (r *SiteRobot) recordControlState() {
	if r.capture == nil {
		return
	}
	r.capture.Event(r.serial, "state", map[string]any{
		"position": r.observed.Pose.Position, "yaw": r.observed.Pose.Yaw,
		"poseCaptured": r.observed.Pose.Captured, "scanReceived": r.observed.CloudReceived,
		"moving": r.moving, "message": r.message, "sequence": r.commandSequence,
		"frame": r.frame, "poseEpoch": r.poseEpoch,
		"lookState": r.lookState, "discoveryState": r.discoveryState,
		"coalescedClouds": r.coalescedCloudObservations, "coalescedJoints": r.coalescedJointObservations,
	})
}
