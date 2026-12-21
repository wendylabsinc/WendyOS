package twin

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

const roomCaptureEnv = "TWIN_GO2_ROOM_CAPTURE"

type roomCapture struct {
	Room     string `json:"room_id"`
	Model    string `json:"model_revision"`
	Digest   string `json:"room_sha256"`
	Robot    string `json:"robot_id"`
	Campaign string `json:"campaign"`
	Revision string `json:"campaign_revision"`
}

func parseRoomCapture(raw string) (*roomCapture, error) {
	if raw == "" {
		return nil, nil
	}
	var c roomCapture
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	digest := regexp.MustCompile(`^[a-f0-9]{64}$`)
	if len(raw) > 1024 || d.Decode(&c) != nil || d.Decode(new(any)) != io.EOF ||
		!validID(c.Room) || !validID(c.Model) || !digest.MatchString(c.Digest) || !digest.MatchString(c.Revision) ||
		!regexp.MustCompile(`^go2-[a-f0-9]{24}$`).MatchString(c.Robot) ||
		!regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`).MatchString(c.Campaign) {
		return nil, errors.New("invalid " + roomCaptureEnv)
	}
	return &c, nil
}

// Verify the exact named campaign before requesting any physical samples.
// The agent checks the capture identity again atomically with the write.
func (c roomCapture) episode(ctx context.Context, data pb.DataServiceClient) string {
	plan, err := data.CampaignInspect(ctx, &pb.DataCampaignInspectRequest{Name: c.Campaign})
	if err != nil || plan.GetName() != c.Campaign || plan.GetRevision() != c.Revision || plan.GetState() != "armed" {
		return ""
	}
	state, err := data.Status(ctx, &pb.DataStatusRequest{})
	if err != nil || !state.GetReportsInProgress() {
		return ""
	}
	id := ""
	for _, row := range state.GetInProgress() {
		if row.GetCampaignName() != c.Campaign || row.GetState() != "recording" {
			continue
		}
		if id != "" || row.GetId() == "" || !slices.Contains(row.GetSources(), "applications") {
			return ""
		}
		id = row.GetId()
	}
	return id
}

func (c roomCapture) pairing(ctx context.Context, s *Server) string {
	robot, err := s.connectedGo2(ctx)
	if err != nil || !unitree.ValidSerial(robot.GetSerial()) || go2Entity(robot.GetSerial()) != c.Robot {
		return ""
	}
	return robot.GetSerial()
}

type recordedGo2Pose struct {
	x, y, z, yaw float64
	at, expires  time.Time
}

func (c roomCapture) measured(reading twinrobot.SensorReading, now time.Time) *recordedGo2Pose {
	snap := reading.Snapshot
	at := time.Unix(0, snap.PoseCapturedUnixNanos)
	fix := roomGo2Reading{Lidar: reading.Lidar, Odometry: reading.Odometry, Expires: float64(at.Add(sitenav.MaxAge).UnixNano()) / 1e9}
	fix.observedPose(snap, c.Room+"/"+c.Model, c.Digest, now)
	if fix.Pose != nil && snap.Pose && !at.After(now) && now.Before(at.Add(sitenav.MaxAge)) && math.Abs(snap.FloorY) < 10000 && math.Hypot(snap.X, snap.Z) < 1500 {
		// The aligned native snapshot is already metric Y-up. The mobile
		// display's plan coordinates would invert Z a second time.
		return &recordedGo2Pose{snap.X, snap.FloorY, snap.Z, snap.Yaw, at, time.UnixMilli(int64(fix.Expires * 1000))}
	}
	return nil
}

// Inspect only already open, measured observers. Status never renews an
// operator lease and readGo2Feed cannot create a camera subscription.
func (c roomCapture) current(s *Server, serial string, geometry *twinrobot.SiteFusionRequest) *recordedGo2Pose {
	s.mu.Lock()
	session := s.observers[serial]
	s.mu.Unlock()
	var state twinrobot.SiteRobotSnapshot
	if session != nil && session.serial == serial {
		state = session.robot.Status()
		if fix := c.measured(twinrobot.SensorReading{Snapshot: state, Odometry: state.Pose, Lidar: state.ScanReady}, time.Now()); fix != nil {
			return fix
		}
	}
	if geometry == nil || !strings.EqualFold(geometry.Frame, c.Room+"/"+c.Model) {
		return nil
	}
	var live robotReading
	s.readGo2Feed(serial, c.Room+"/"+c.Model, state.Moving, &live)
	if live.frame != c.Digest {
		return nil
	}
	floor, err := geometry.RoomFloorY()
	if err != nil || !roomFloorPoint(geometry.Architecture, live.pose.X, live.pose.Y, floor) {
		return nil
	}
	return &recordedGo2Pose{live.pose.X, floor, -live.pose.Y, live.pose.Heading, time.UnixMilli(live.positionAt), time.UnixMilli(live.expiresAt)}
}

func (c roomCapture) observation(reading twinrobot.SensorReading, fix *recordedGo2Pose, now time.Time) map[string]any {
	value := map[string]any{"robot": "go2", "robot_id": c.Robot, "online": true, "scan_key": c.Digest[:16], "room_sha256": c.Digest, "status": "unavailable"}
	if n := reading.BatteryPercent; n != nil && *n >= 0 && *n <= 100 && !reading.BatteryObserved.After(now) && now.Sub(reading.BatteryObserved) < time.Second {
		value["battery_percent"], value["battery_age_s"] = *n, now.Sub(reading.BatteryObserved).Seconds()
	}
	if fix == nil {
		fix = c.measured(reading, now)
	}
	if fix != nil && !fix.at.After(now) && now.Before(fix.expires) {
		value["position"] = map[string]float64{"x": fix.x, "y": fix.y, "z": fix.z}
		value["status"], value["heading_deg"], value["age_s"] = "placed", math.Remainder(fix.yaw, 2*math.Pi)*180/math.Pi, now.Sub(fix.at).Seconds()
	}
	return value
}

func (c roomCapture) sample(ctx context.Context, s *Server, socket string) error {
	frame := c.Room + "/" + c.Model
	if s.Store.matchesPoseRoom(c.Room, frame, c.Digest) != nil {
		return nil
	}
	episode := c.episode(ctx, pb.NewDataServiceClient(s.Conn))
	if episode == "" {
		return nil
	}
	serial := c.pairing(ctx, s)
	if serial == "" {
		return nil
	}
	room, err := s.Store.Frame(frame)
	if err != nil {
		return nil
	}
	var geometry *twinrobot.SiteFusionRequest
	if g := room.LocalizationGeometry; g != nil && strings.EqualFold(g.Frame, frame) {
		input := room.localizationMap(frame, serial)
		geometry = &input
	}
	fix := c.current(s, serial, geometry)
	if fix != nil {
		geometry = nil
	}
	reading, err := twinrobot.ReadGo2RoomTelemetry(ctx, s.Conn, serial, geometry, s.roomReads.listen(serial, frame, c.Digest))
	if err != nil || ctx.Err() != nil || c.pairing(ctx, s) != serial || s.Store.matchesPoseRoom(c.Room, frame, c.Digest) != nil {
		return nil
	}
	s.roomReads.measured(serial, frame, c.Digest, reading)
	value := c.observation(reading, fix, time.Now())
	target := map[string]string{"campaign": c.Campaign, "campaign_revision": c.Revision, "episode_id": episode}
	payload, err := json.Marshal(map[string]any{"version": 1, "type": "campaign_event", "target": target,
		"name": "wendy.robot-site-pose.v1", "value": value})
	if err != nil {
		return err
	}
	return writeRoomEvent(ctx, socket, payload)
}

// The app-scoped socket uses a length-prefixed JSON request and ack. Never
// retry a failed write with the unscoped event type or on the next episode.
func writeRoomEvent(ctx context.Context, socket string, payload []byte) error {
	d := net.Dialer{Timeout: 200 * time.Millisecond}
	conn, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err = conn.SetDeadline(time.Now().Add(250 * time.Millisecond)); err != nil {
		return err
	}
	if _, err = io.Copy(conn, bytes.NewReader(append(binary.BigEndian.AppendUint32(nil, uint32(len(payload))), payload...))); err != nil {
		return err
	}
	var size uint32
	var ack struct {
		Version int
		State   string
	}
	if binary.Read(conn, binary.BigEndian, &size) != nil || size > 1024 ||
		json.NewDecoder(io.LimitReader(conn, int64(size))).Decode(&ack) != nil || ack.Version != 1 || ack.State != "recorded" {
		return errors.New("room observation not recorded")
	}
	return nil
}

func (c roomCapture) run(ctx context.Context, s *Server, socket string) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var warned time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick, cancel := context.WithTimeout(ctx, time.Second)
			err := c.sample(tick, s, socket)
			cancel()
			if err != nil && time.Since(warned) > time.Minute {
				log.Print("Go2 room recording unavailable. Check campaign scope and agent support.")
				warned = time.Now()
			}
		}
	}
}
