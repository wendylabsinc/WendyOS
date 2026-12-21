package twin

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
)

func roomRecordingFixture(t *testing.T) (*Store, roomCapture) {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	saved := room()
	saved.Model = []byte("PK\x03\x04model")
	if _, err = store.Put(saved); err != nil {
		t.Fatal(err)
	}
	_, digest, err := store.poseRoomIdentity(saved.Site.ID)
	if err != nil {
		t.Fatal(err)
	}
	return store, roomCapture{Room: saved.Site.ID, Model: saved.Site.ModelRevision, Digest: digest, Robot: go2Entity("GO2ONE"), Campaign: "demo", Revision: strings.Repeat("c", 64)}
}

func TestGo2RoomCaptureOptIn(t *testing.T) {
	if c, err := parseRoomCapture(""); c != nil || err != nil {
		t.Fatal("enabled without opt-in")
	}
	_, cfg := roomRecordingFixture(t)
	raw, _ := json.Marshal(cfg)
	if err := appconfig.ValidateEnvEntries([]string{roomCaptureEnv + "=" + string(raw)}); err != nil {
		t.Fatal(err)
	}
	if c, err := parseRoomCapture(string(raw)); err != nil || *c != cfg {
		t.Fatal(c, err)
	}
	for _, bad := range []string{"{}", string(raw) + string(raw), strings.Replace(string(raw), cfg.Robot, "GO2ONE", 1),
		strings.Replace(string(raw), cfg.Digest, cfg.Digest[:16], 1), strings.Replace(string(raw), cfg.Revision, cfg.Revision[:8], 1),
		strings.Replace(string(raw), "{", "{\"video\":true,", 1)} {
		if _, err := parseRoomCapture(bad); err == nil {
			t.Fatal("invalid opt-in was accepted")
		}
	}
}

func TestGo2RoomCaptureAlignmentAndBattery(t *testing.T) {
	_, cfg := roomRecordingFixture(t)
	now := time.Now()
	age := 100.0
	soc := 0
	snapshot := twinrobot.SiteRobotSnapshot{Frame: cfg.Room + "/" + cfg.Model, Aligned: true, Pose: true, MeasurementsReady: true,
		PoseCapturedUnixNanos: now.Add(-100 * time.Millisecond).UnixNano(), PoseCaptureAgeMS: &age, PoseReceivedAgeMS: &age, ScanAgeMS: &age,
		X: 1.75, FloorY: -.81, Z: 2.25, Yaw: -math.Pi / 2}
	reading := twinrobot.SensorReading{Snapshot: snapshot, Odometry: true, Lidar: true, BatteryPercent: &soc, BatteryObserved: now}
	v := cfg.observation(reading, nil, now)
	p := v["position"].(map[string]float64)
	if v["status"] != "placed" || v["heading_deg"] != -90.0 || v["age_s"] != .1 ||
		p["x"] != 1.75 || p["y"] != -.81 || p["z"] != 2.25 || v["scan_key"] != cfg.Digest[:16] {
		t.Fatal(v)
	}
	for _, bad := range []func(*twinrobot.SiteRobotSnapshot){
		func(s *twinrobot.SiteRobotSnapshot) { s.Frame = "other/model" },
		func(s *twinrobot.SiteRobotSnapshot) { s.Aligned = false },
		func(s *twinrobot.SiteRobotSnapshot) { s.FloorY = math.NaN() },
		func(s *twinrobot.SiteRobotSnapshot) { s.PoseCapturedUnixNanos = now.Add(-time.Second).UnixNano() },
		func(s *twinrobot.SiteRobotSnapshot) { s.UsingArrivalTiming = true },
		func(s *twinrobot.SiteRobotSnapshot) { s.ScanAgeMS = nil },
	} {
		next := reading
		bad(&next.Snapshot)
		v = cfg.observation(next, nil, now)
		if v["position"] != nil || v["heading_deg"] != nil || v["age_s"] != nil || v["status"] != "unavailable" ||
			v["battery_percent"] != 0 || v["battery_age_s"] != 0.0 {
			t.Fatal(v)
		}
	}
	for _, age := range []time.Duration{-time.Second, time.Second} {
		reading.BatteryObserved = now.Add(age)
		if cfg.observation(reading, nil, now)["battery_percent"] != nil {
			t.Fatal("accepted stale or future BMS")
		}
	}
}

func TestGo2RoomCaptureRequiresCompleteArrivalProofForAlignedOdometry(t *testing.T) {
	_, cfg := roomRecordingFixture(t)
	now, age := time.Now(), 85.0
	frame := cfg.Room + "/" + cfg.Model
	snapshot := twinrobot.SiteRobotSnapshot{
		Frame: frame, Pose: true, Aligned: true, ScanReady: true, MeasurementsReady: true,
		PoseCapturedUnixNanos: now.Add(-85 * time.Millisecond).UnixNano(), PoseReceivedAgeMS: &age,
		PoseCaptureAgeMS: &age, ScanAgeMS: &age, X: 2, FloorY: -.86, Z: -1.5, Yaw: .5,
		UsingArrivalTiming: true, TimingUnavailable: true, SupervisedArrival: true, SupervisedArrivalReady: true,
	}
	read := func(s twinrobot.SiteRobotSnapshot) twinrobot.SensorReading {
		return twinrobot.SensorReading{Snapshot: s, Odometry: true, Lidar: true}
	}
	fix := cfg.measured(read(snapshot), now)
	live := measuredGo2Reading("GO2ONE", frame, cfg.Digest, read(snapshot), now)
	if fix == nil || fix.x != 2 || fix.z != -1.5 || !fix.expires.Before(now.Add(216*time.Millisecond)) ||
		live.Pose == nil || live.Method != "assisted_lidar_odometry" || live.Pose.Y != 1.5 {
		t.Fatal("live and replay should agree on verified odometry", fix, live)
	}
	strict := roomGo2Reading{Lidar: true, Odometry: true, Expires: roomClock(now.Add(time.Second))}
	strict.mapPose(snapshot, frame, cfg.Digest, now)
	if strict.Pose != nil {
		t.Fatal("a rounded scan was passed off as a capture-timed pose")
	}
	for _, change := range []func(*twinrobot.SiteRobotSnapshot){
		func(s *twinrobot.SiteRobotSnapshot) { s.Aligned = false },
		func(s *twinrobot.SiteRobotSnapshot) { s.Frame = "wrong" },
		func(s *twinrobot.SiteRobotSnapshot) { s.SupervisedArrivalReady = false },
		func(s *twinrobot.SiteRobotSnapshot) { s.SupervisedArrival = false },
		func(s *twinrobot.SiteRobotSnapshot) { s.UsingArrivalTiming = false },
		func(s *twinrobot.SiteRobotSnapshot) { s.TimingUnavailable = false },
		func(s *twinrobot.SiteRobotSnapshot) { s.ScanReady = false },
		func(s *twinrobot.SiteRobotSnapshot) { s.StopUnconfirmed = true },
		func(s *twinrobot.SiteRobotSnapshot) {
			s.PoseCapturedUnixNanos = now.Add(-301 * time.Millisecond).UnixNano()
		},
		func(s *twinrobot.SiteRobotSnapshot) { late := 301.0; s.ScanAgeMS = &late },
	} {
		next := snapshot
		change(&next)
		if cfg.measured(read(next), now) != nil || measuredGo2Reading("GO2ONE", frame, cfg.Digest, read(next), now).Pose != nil {
			t.Fatal("unverified position passed into history or live view")
		}
	}
}

func TestGo2RoomCaptureUsesMeasuredExistingPose(t *testing.T) {
	store, cfg := roomRecordingFixture(t)
	frame, serial := cfg.Room+"/"+cfg.Model, "GO2ONE"
	now, age := time.Now(), 100.0
	robot := &reopenRobot{state: twinrobot.SiteRobotSnapshot{
		Frame: frame, Pose: true, Aligned: true, ScanReady: true, IdleMeasurementsReady: true,
		PoseCapturedUnixNanos: now.Add(-100 * time.Millisecond).UnixNano(), PoseReceivedAgeMS: &age,
		PoseCaptureAgeMS: &age, ScanAgeMS: &age, X: 2, FloorY: -.86, Z: -1.5, Yaw: .5,
	}}
	s := &Server{Store: store, observers: map[string]*robotSession{serial: {serial: serial, robot: robot}}}
	fix := cfg.current(s, serial, nil)
	if fix == nil || fix.x != 2 || fix.y != -.86 || fix.z != -1.5 || robot.lastStop != 0 || robot.releases != 0 {
		t.Fatal("existing observer could not be read passively", fix)
	}
	if cfg.observation(twinrobot.SensorReading{}, fix, now.Add(time.Second))["position"] != nil {
		t.Fatal("stale observation reused")
	}
	s.observers = nil
	feed := &roomGo2Feed{ctx: t.Context(), track: &go2DisplayTrack{ctx: t.Context(), serial: serial}, frame: frame, digest: cfg.Digest}
	feed.latest = roomGo2Reading{Status: "located", Method: "lidar_odometry", Source: "physical", Frame: frame,
		Digest: cfg.Digest, Serial: serial, Observed: float64(now.Add(-80*time.Millisecond).UnixMilli()) / 1000,
		Expires: float64(now.Add(500*time.Millisecond).UnixMilli()) / 1000, Pose: &roomGo2Pose{X: 1, Y: 2, Heading: .42}}
	s.roomFeeds = map[string]*roomGo2Feed{cfg.Room: feed}
	geometry := localizationGeometryFixture(frame)
	for i := 1; i < len(geometry.Architecture); i += 3 {
		geometry.Architecture[i] -= .86
	}
	fix = cfg.current(s, serial, &geometry)
	if fix == nil || fix.x != 1 || math.Abs(fix.y+.86) > .001 || fix.z != -2 || fix.yaw != .42 {
		t.Fatal("did not transform the registered plan point onto the measured room floor", fix)
	}
	geometry.Frame = "another/model"
	if cfg.current(s, serial, nil) != nil || cfg.current(s, serial, &geometry) != nil {
		t.Fatal("position without matching floor geometry")
	}
	geometry.Frame = frame
	feed.latest.Pose.X = 9
	if cfg.current(s, serial, &geometry) != nil {
		t.Fatal("position outside measured floor")
	}
}

type roomRecordingConn struct {
	grpc.ClientConnInterface
	t               *testing.T
	cfg             roomCapture
	mode            string
	reads, pairings int
}

func (c *roomRecordingConn) Invoke(_ context.Context, method string, _ any, out any, _ ...grpc.CallOption) error {
	switch method {
	case pb.DataService_CampaignInspect_FullMethodName:
		r := out.(*pb.DataCampaign)
		r.Name, r.State, r.Revision = c.cfg.Campaign, "armed", c.cfg.Revision
		if c.mode == "disarmed" {
			r.State = "disarmed"
		}
	case pb.DataService_Status_FullMethodName:
		r := out.(*pb.DataStatusResponse)
		r.ReportsInProgress = true
		row := &pb.DataEpisode{Id: "episode", CampaignName: c.cfg.Campaign, State: "recording", Sources: []string{"applications"}}
		if c.mode == "sealing" {
			row.State = "sealing"
		}
		if c.mode == "no-apps" {
			row.Sources = nil
		}
		r.InProgress = []*pb.DataEpisode{row}
		if c.mode == "two-episodes" {
			r.InProgress = append(r.InProgress, row)
		}
	case pb.WendyUnitreeService_ListUnitreePairings_FullMethodName:
		c.pairings++
		r := out.(*pb.ListUnitreePairingsResponse)
		r.Robots = []*pb.UnitreeRobot{{Serial: "GO2ONE", Connected: true, Paired: true}}
		if c.mode == "ambiguous" || c.mode == "changed" && c.pairings > 1 {
			r.Robots = append(r.Robots, &pb.UnitreeRobot{Serial: "GO2TWO", Connected: true, Paired: true})
		}
	case pb.WendyTimeSyncService_GetClock_FullMethodName:
		out.(*pb.GetClockResponse).UnixNanos = time.Now().UnixNano()
	default:
		c.t.Fatal("unexpected RPC", method)
	}
	return nil
}
func (c *roomRecordingConn) NewStream(ctx context.Context, _ *grpc.StreamDesc, method string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
	if method != pb.WendyUnitreeRobotService_Stream_FullMethodName {
		c.t.Fatal("unexpected stream", method)
	}
	c.reads++
	return &roomRecordingStream{ctx: ctx, c: c}, nil
}

type roomRecordingStream struct {
	grpc.ClientStream
	ctx  context.Context
	c    *roomRecordingConn
	sent bool
}

func (s *roomRecordingStream) Context() context.Context { return s.ctx }
func (s *roomRecordingStream) CloseSend() error         { return nil }
func (s *roomRecordingStream) SendMsg(msg any) error {
	q := msg.(*pb.UnitreeStreamRequest)
	topics := []string{sitenav.JointTopic}
	if s.c.mode == "localization" {
		topics = append(topics, sitenav.PoseTopic, sitenav.CloudTopic)
	}
	if q.Serial != "GO2ONE" || q.Video || !slices.Equal(q.Topics, topics) {
		s.c.t.Fatal("unexpected sensor request", q)
	}
	return nil
}
func (s *roomRecordingStream) RecvMsg(msg any) error {
	if s.sent {
		return io.EOF
	}
	s.sent = true
	packet := &pb.UnitreeTopicMessage{Topic: sitenav.JointTopic, ReceivedUnixNanos: time.Now().UnixNano(), Data: []byte(`{"topic":"rt/lf/lowstate","data":{"bms_state":{"soc":72},"private":"never store this"}}`)}
	msg.(*pb.UnitreeStreamMessage).Kind = &pb.UnitreeStreamMessage_Topic{Topic: packet}
	return nil
}

func TestGo2RoomCaptureScope(t *testing.T) {
	store, cfg := roomRecordingFixture(t)
	for _, mode := range []string{"disarmed", "sealing", "no-apps", "two-episodes", "ambiguous", "other-robot", "other-room", "other-model", "other-scan", "other-campaign", "other-revision", "changed"} {
		t.Run(mode, func(t *testing.T) {
			conn := &roomRecordingConn{t: t, cfg: cfg, mode: mode}
			changed := cfg
			switch mode {
			case "other-robot":
				changed.Robot = go2Entity("GO2TWO")
			case "other-room":
				changed.Room = room().Site.ID
			case "other-model":
				changed.Model = room().Site.ModelRevision
			case "other-scan":
				changed.Digest = strings.Repeat("f", 64)
			case "other-campaign":
				changed.Campaign = "other"
			case "other-revision":
				changed.Revision = strings.Repeat("a", 64)
			}
			if err := changed.sample(t.Context(), &Server{Conn: conn, Store: store}, ""); err != nil || (mode != "changed" && conn.reads != 0) {
				t.Fatalf("unapproved sample: %v, %d", err, conn.reads)
			}
		})
	}
	conn := &roomRecordingConn{t: t, cfg: cfg, mode: "localization"}
	reading, err := twinrobot.ReadGo2RoomTelemetry(t.Context(), conn, "GO2ONE", &twinrobot.SiteFusionRequest{})
	if err != nil || conn.reads != 1 || reading.BatteryPercent == nil || *reading.BatteryPercent != 72 || reading.Snapshot.Aligned {
		t.Fatal("expected BMS even when the stream ends before a complete scan", err)
	}
}

func TestGo2RoomCaptureTargetedEvent(t *testing.T) {
	store, cfg := roomRecordingFixture(t)
	conn := &roomRecordingConn{t: t, cfg: cfg}
	dir, err := os.MkdirTemp("/tmp", "room-event-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "data.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_ = ln.SetDeadline(time.Now().Add(2 * time.Second))
	result := make(chan []byte, 1)
	go func() {
		defer close(result)
		peer, err := ln.AcceptUnix()
		if err != nil {
			return
		}
		defer peer.Close()
		var size uint32
		if binary.Read(peer, binary.BigEndian, &size) != nil || size > 1024 {
			return
		}
		payload := make([]byte, size)
		if _, err := io.ReadFull(peer, payload); err != nil {
			return
		}
		ack := []byte(`{"version":1,"state":"recorded"}`)
		_, _ = peer.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(ack))), ack...))
		result <- payload
	}()
	err = cfg.sample(t.Context(), &Server{Conn: conn, Store: store}, path)
	if err != nil {
		t.Fatal(err)
	}
	payload := <-result
	var row struct {
		Type, Name string
		Target     map[string]string
		Value      map[string]any
	}
	if json.Unmarshal(payload, &row) != nil || row.Type != "campaign_event" || row.Name != "wendy.robot-site-pose.v1" ||
		row.Target["campaign"] != cfg.Campaign || row.Target["campaign_revision"] != cfg.Revision || row.Target["episode_id"] != "episode" ||
		row.Value["battery_percent"] != 72.0 || row.Value["robot_id"] != cfg.Robot || row.Value["position"] != nil ||
		bytes.Contains(payload, []byte("GO2ONE")) || bytes.Contains(payload, []byte("private")) || conn.reads != 1 {
		t.Fatalf("invalid record %s", payload)
	}
}
