package twin

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

type roomGo2Pose struct {
	X       float64 `json:"x_m"`
	Y       float64 `json:"y_m"`
	Heading float64 `json:"heading_rad"`
}
type roomGo2Reading struct {
	NavigationBlockedReason string            `json:"navigation_blocked_reason,omitempty"`
	LastKnown               *roomGo2LastKnown `json:"last_known,omitempty"`
	Paired                  *bool             `json:"paired,omitempty"`
	TrackingState           string            `json:"tracking_state,omitempty"`
	Status                  string            `json:"status"`
	Source                  string            `json:"source"`
	Serial                  string            `json:"serial,omitempty"`
	Name                    string            `json:"name,omitempty"`
	Frame                   string            `json:"frame,omitempty"`
	Digest                  string            `json:"room_sha256,omitempty"`
	Observed                float64           `json:"observed_at,omitempty"`
	Expires                 float64           `json:"expires_at,omitempty"`
	Registered              float64           `json:"registered_at,omitempty"`
	RegistrationExpires     float64           `json:"registration_expires_at,omitempty"`
	Camera                  bool              `json:"camera"`
	Lidar                   bool              `json:"lidar"`
	Odometry                bool              `json:"odometry"`
	Pose                    *roomGo2Pose      `json:"pose,omitempty"`
	Method                  string            `json:"method,omitempty"`
	SampleID                string            `json:"odometry_sample_id,omitempty"`
	OdomReference           *roomGo2Pose      `json:"odometry_reference,omitempty"`
	Reason                  string            `json:"reason,omitempty"`
}

// A fresh odometry position is in the robot's local frame until its alignment
// identifies this exact saved room. Arrival-only timing cannot qualify a pose.
func (out *roomGo2Reading) mapPose(s twinrobot.SiteRobotSnapshot, frame, digest string, now time.Time) {
	if s.UsingArrivalTiming || s.TimingUnavailable {
		return
	}
	out.alignedPose(s, frame, digest, now, "lidar_odometry", 750*time.Millisecond)
}

func (out *roomGo2Reading) alignedPose(s twinrobot.SiteRobotSnapshot, frame, digest string, now time.Time, method string, maxAge time.Duration) {
	if !out.Lidar || !out.Odometry || s.Disconnected || !s.Aligned || !strings.EqualFold(s.Frame, frame) || (!s.IdleMeasurementsReady && !s.MeasurementsReady) {
		return
	}
	for _, age := range []*float64{s.PoseCaptureAgeMS, s.PoseReceivedAgeMS, s.ScanAgeMS} {
		if age == nil || math.IsNaN(*age) || *age < -50 || *age > float64(maxAge.Milliseconds()) {
			return
		}
	}
	for _, v := range []float64{s.X, s.Z, s.Yaw} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return
		}
	}
	age := max(0, *s.PoseCaptureAgeMS, *s.PoseReceivedAgeMS, *s.ScanAgeMS)
	expiry := float64(now.UnixMilli())/1000 + maxAge.Seconds() - age/1000
	if expiry <= float64(now.UnixMilli())/1000 {
		return
	}
	out.Status = "located"
	out.Method = method
	out.Frame = strings.ToLower(frame)
	out.Digest = digest
	out.Pose = &roomGo2Pose{s.X, -s.Z, s.Yaw}
	out.Expires = min(out.Expires, expiry)
	out.Reason = ""
}

func (s *Server) roomGo2(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	out := roomGo2Reading{Status: "unavailable", Source: "physical"}
	defer func() { _ = json.NewEncoder(w).Encode(out) }()
	id := r.PathValue("id")
	if !validID(id) {
		w.WriteHeader(http.StatusBadRequest)
		out.Reason = "Invalid room ID."
		return
	}
	frame, digest, err := s.Store.poseRoomIdentity(id)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		out.Reason = "Saved room unavailable."
		return
	}
	frame = strings.ToLower(frame)
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	robot, err := s.pairedRoomGo2(ctx)
	if err != nil {
		out.Frame, out.Digest = frame, digest
		if errors.Is(err, errGo2Unpaired) {
			paired := false
			out.Paired = &paired
		}
		if robot != nil {
			out.Serial, out.Name = robot.Serial, robot.Name
			out.LastKnown = s.Store.go2History(out, time.Now())
		}
		out.Reason = err.Error()
		return
	}
	track := s.watchDisplayGo2(robot.Serial)
	feed := s.roomGo2Feed(track, frame, digest)
	out = feed.read(ctx)
	out.Name = robot.Name
	track.fill(&out, time.Now())
	if s.Store.matchesPoseRoom(id, frame, digest) != nil {
		out.Status = "observing"
		out.Pose = nil
		out.Method = ""
		out.Reason = "The room changed while locating the Go2."
		return
	}
	history := s.Store.go2History(out, time.Now())
	if out.Pose == nil {
		out.LastKnown = history
	}
}

var errGo2Unpaired = errors.New("No Go2 is paired with this gateway.")

func (s *Server) connectedGo2(ctx context.Context) (*pb.UnitreeRobot, error) {
	robot, err := s.pairedRoomGo2(ctx)
	if err != nil {
		return nil, err
	}
	return robot, nil
}

func (s *Server) pairedRoomGo2(ctx context.Context) (*pb.UnitreeRobot, error) {
	if s.Conn == nil {
		return nil, errors.New("Gateway connection unavailable.")
	}
	list, err := pb.NewWendyUnitreeServiceClient(s.Conn).ListUnitreePairings(ctx, &pb.ListUnitreePairingsRequest{})
	if err != nil {
		return nil, errors.New("Go2 pairing status unavailable.")
	}
	var robot, paired *pb.UnitreeRobot
	count := 0
	for _, candidate := range list.GetRobots() {
		if !candidate.GetPaired() {
			continue
		}
		count++
		paired = candidate
		if candidate.GetConnected() {
			if robot != nil {
				return nil, errors.New("Multiple Go2s are connected to this gateway.")
			}
			robot = candidate
		}
	}
	if robot == nil {
		if count == 0 {
			return nil, errGo2Unpaired
		}
		if count == 1 {
			return paired, errors.New("The paired Go2 is offline.")
		}
		return nil, errors.New("No paired Go2 is connected to this gateway.")
	}
	return robot, nil
}
