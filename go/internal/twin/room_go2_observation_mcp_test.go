package twin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pierrec/lz4/v4"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func observationMCP(t *testing.T, client *sdk.ClientSession, tool string, args any) map[string]any {
	t.Helper()
	result, err := client.CallTool(t.Context(), &sdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil || result.IsError || len(result.Content) != 0 {
		t.Fatalf("%s failed: %v, %#v", tool, err, result)
	}
	out, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("%s missing structured output", tool)
	}
	return out
}

func TestRoomGo2ObservationMCP(t *testing.T) {
	store, cfg := roomRecordingFixture(t)
	goal := roomGo2Target{"GO2ONE", cfg.Room, cfg.Model, cfg.Digest}
	conn := &roomRecordingConn{t: t, cfg: cfg}
	server := &Server{Store: store, Conn: conn}
	session, _ := testMCPSession(t, server)
	list := observationMCP(t, session, "room_go2_pairings", nil)
	row := list["robots"].([]any)[0].(map[string]any)
	if row["serial"] != goal.Serial || row["connected"] != true || len(row) != 3 {
		t.Fatal(list)
	}
	passive := observationMCP(t, session, "room_go2_pose", goal)
	if passive["status"] != "observing" || passive["source"] != "physical" || passive["pose"] != nil || passive["observed_at"] != nil {
		t.Fatal("missing source was reported as live", passive)
	}
	age := 40.0
	now := time.Now()
	snap := twinrobot.SiteRobotSnapshot{Frame: goal.frame(), Pose: true, Aligned: true, ScanReady: true, IdleMeasurementsReady: true,
		PoseCapturedUnixNanos: now.Add(-40 * time.Millisecond).UnixNano(), PoseCaptureAgeMS: &age, PoseReceivedAgeMS: &age, ScanAgeMS: &age,
		X: 1.75, Z: -2.25, Yaw: -math.Pi / 2}
	server.roomReads.measured(goal.Serial, goal.frame(), goal.Digest, twinrobot.SensorReading{Snapshot: snap, Lidar: true, Odometry: true})
	listen := server.roomReads.listen(goal.Serial, goal.frame(), goal.Digest)
	listen(&pb.UnitreeTopicMessage{Topic: sitenav.JointTopic, ReceivedUnixNanos: now.UnixNano(), Data: []byte(
		`{"topic":"rt/lf/lowstate","data":{"motor_state":[` + strings.Repeat(`{"q":0},`, 11) + `{"q":-2}]}}`)}, 0)
	fix := observationMCP(t, session, "room_go2_pose", goal)
	if fix["model3d"].(map[string]any)["sha256"] != go2Model.SHA256 || fix["jointPose"].(map[string]any)["positions"].([]any)[11] != float64(-2) {
		t.Fatal("missing measured leg angles", fix)
	}
	p, ok := fix["pose"].(map[string]any)
	if !ok || fix["status"] != "located" || fix["frame"] != goal.frame() || fix["serial"] != goal.Serial ||
		fix["room_sha256"] != goal.Digest || fix["method"] != "lidar_odometry" || fix["lidar"] != true || fix["odometry"] != true ||
		fix["observed_at"] != roomClock(time.Unix(0, snap.PoseCapturedUnixNanos)) || fix["expires_at"].(float64) > roomClock(now.Add(sitenav.MaxAge)) ||
		p["x_m"] != 1.75 || p["y_m"] != 2.25 || p["heading_rad"] != -math.Pi/2 {
		t.Fatal(fix)
	}
	for _, mutate := range []func(*roomGo2Target){
		func(q *roomGo2Target) { q.Digest = strings.Repeat("3", 64) },
		func(q *roomGo2Target) { q.Room = "91171a00-6fa3-4468-8ba3-bbdc5c6ebcc2" },
		func(q *roomGo2Target) { q.Revision = "other" },
		func(q *roomGo2Target) { q.Serial = "OTHER" },
	} {
		bad := goal
		mutate(&bad)
		for _, tool := range []string{"room_go2_pose", "room_go2_scan"} {
			got := observationMCP(t, session, tool, bad)
			if got["status"] != "unavailable" || got["pose"] != nil || got["points"] != nil {
				t.Fatal(got)
			}
		}
	}
	for _, bad := range []string{
		`{"serial":"GO2ONE","serial":"GO2TWO"}`, `{"Serial":"GO2ONE"}`,
		`{"serial":"GO2ONE","action":"move"}`, `{"serial":"GO2 ONE"}`, `{"serial":null}`, `{"serial":""}`,
	} {
		if _, ok := roomGo2Arguments("room_go2_battery", json.RawMessage(bad)); ok {
			t.Fatal("accepted", bad)
		}
	}
	if conn.reads != 0 || len(server.roomFeeds) != 0 || len(server.observers) != 0 {
		t.Fatal("observation started a device stream")
	}
}

func TestRoomGo2ObservationAfterControllerDisconnect(t *testing.T) {
	store, cfg := roomRecordingFixture(t)
	goal := roomGo2Target{"GO2ONE", cfg.Room, cfg.Model, cfg.Digest}
	conn := &roomRecordingConn{t: t, cfg: cfg}
	robot := &commandRobot{state: twinrobot.SiteRobotSnapshot{Disconnected: true}}
	lastActivity := time.Now().Add(-time.Hour)
	controller := &robotSession{serial: goal.Serial, robot: robot, lastActivity: lastActivity}
	server := &Server{Store: store, Conn: conn}
	server.initialize()
	server.observers[goal.Serial] = controller
	session, _ := testMCPSession(t, server)
	read := func() map[string]any { return observationMCP(t, session, "room_go2_pose", goal) }
	// A stopped controller must not lend its old transform to a new scan.
	now := time.Now()
	feed := &roomGo2Feed{ctx: t.Context(), frame: goal.frame(), digest: goal.Digest,
		track: &go2DisplayTrack{ctx: t.Context(), serial: goal.Serial}}
	feed.latest = roomGo2Reading{Status: "located", Method: "operator_odometry", Serial: goal.Serial, Source: "physical",
		Frame: goal.frame(), Digest: goal.Digest, Pose: &roomGo2Pose{X: 9}, Observed: roomClock(now.Add(-time.Millisecond)), Expires: roomClock(now.Add(time.Second))}
	server.roomFeeds = map[string]*roomGo2Feed{goal.Room: feed}
	checkObserving := func() {
		t.Helper()
		v := read()
		if v["status"] != "observing" || v["source"] != "physical" || v["serial"] != goal.Serial ||
			v["frame"] != goal.frame() || v["room_sha256"] != goal.Digest || v["pairing"] != nil || v["pose"] != nil {
			t.Fatal("connected robot should be available for fresh scan matching", v)
		}
	}
	checkObserving()
	age := 40.0
	fresh := twinrobot.SensorReading{Lidar: true, Odometry: true, Snapshot: twinrobot.SiteRobotSnapshot{
		Frame: goal.frame(), Pose: true, Aligned: true, ScanReady: true, IdleMeasurementsReady: true,
		PoseCapturedUnixNanos: time.Now().Add(-40 * time.Millisecond).UnixNano(), PoseCaptureAgeMS: &age, PoseReceivedAgeMS: &age, ScanAgeMS: &age,
		X: 1.75, Z: -2.25, Yaw: -.25,
	}}
	server.roomReads.measured(goal.Serial, goal.frame(), goal.Digest, fresh)
	if v := read(); v["status"] != "located" || v["method"] != "lidar_odometry" || v["pose"].(map[string]any)["x_m"] != 1.75 {
		t.Fatal("lost an independent measured position", v)
	}
	robot.state.StopUnconfirmed = true
	if v := read(); v["status"] != "unavailable" || v["pose"] != nil || v["pairing"] != nil {
		t.Fatal("unconfirmed stop must block position recovery without reporting a lost pairing", v)
	}
	robot.state.StopUnconfirmed = false
	server.roomReads.measured("OTHER", goal.frame(), goal.Digest, fresh)
	checkObserving()
	fresh.Snapshot.PoseCapturedUnixNanos = now.Add(-time.Minute).UnixNano()
	server.roomReads.measured(goal.Serial, goal.frame(), goal.Digest, fresh)
	checkObserving()
	if conn.reads != 0 || len(robot.commands) != 0 || server.observers[goal.Serial] != controller || controller.lastActivity != lastActivity {
		t.Fatal("display read changed the controller or opened a stream")
	}
}

func TestRoomGo2ObservationPreservesRegistrationWithoutIssuingTokens(t *testing.T) {
	store, cfg := roomRecordingFixture(t)
	goal := roomGo2Target{"GO2ONE", cfg.Room, cfg.Model, cfg.Digest}
	track := &go2DisplayTrack{ctx: t.Context(), serial: goal.Serial}
	now := time.Now()
	feed := &roomGo2Feed{ctx: t.Context(), track: track, frame: goal.frame(), digest: goal.Digest, lastRead: now.Add(-time.Second)}
	feed.latest = roomGo2Reading{Status: "located", Method: "operator_odometry", Serial: goal.Serial, Source: "physical", Frame: goal.frame(), Digest: goal.Digest,
		Pose: &roomGo2Pose{X: 1, Y: 2, Heading: .7}, Observed: roomClock(now.Add(-100 * time.Millisecond)), Expires: roomClock(now.Add(2 * time.Second)),
		SampleID: "private", OdomReference: &roomGo2Pose{X: 900}, NavigationBlockedReason: "Timing unavailable", Camera: true}
	server := &Server{Store: store, roomFeeds: map[string]*roomGo2Feed{goal.Room: feed}}
	fix := server.roomGo2Position(goal)
	raw, _ := json.Marshal(fix)
	if fix.Status != "located" || fix.NavigationBlockedReason != "Timing unavailable" || !feed.lastRead.Equal(now.Add(-time.Second)) ||
		bytes.Contains(raw, []byte("private")) || bytes.Contains(raw, []byte("odometry_")) || bytes.Contains(raw, []byte("camera")) {
		t.Fatal(string(raw))
	}
	saved := feed.latest
	for _, mutate := range []func(*roomGo2Reading){
		func(r *roomGo2Reading) { r.Source = "simulation" },
		func(r *roomGo2Reading) { r.Serial = "OTHER" },
		func(r *roomGo2Reading) { r.Paired = new(bool) },
		func(r *roomGo2Reading) { r.Digest = strings.Repeat("0", 64) },
		func(r *roomGo2Reading) { r.Observed = roomClock(now.Add(time.Second)) },
		func(r *roomGo2Reading) { r.Expires = roomClock(now) },
		func(r *roomGo2Reading) { r.TrackingState = "reacquiring" },
		func(r *roomGo2Reading) { r.Pose = &roomGo2Pose{Heading: math.Pi + .01} },
		func(r *roomGo2Reading) { r.Method = "lidar_odometry" },
	} {
		feed.latest = saved
		mutate(&feed.latest)
		if got := server.roomGo2Position(goal); got.Pose != nil || got.Status == "located" {
			t.Fatal(got)
		}
	}
}

func TestRoomGo2ObservationRequiresStablePairing(t *testing.T) {
	store, cfg := roomRecordingFixture(t)
	for _, mode := range []string{"ambiguous", "changed"} {
		conn := &roomRecordingConn{t: t, cfg: cfg, mode: mode}
		server := &Server{Store: store, Conn: conn}
		if _, err := server.observeRoomGo2(t.Context(), "room_go2_pose", roomGo2Target{"GO2ONE", cfg.Room, cfg.Model, cfg.Digest}); err == nil || conn.reads != 0 {
			t.Fatal(mode, "accepted a changed connection")
		}
	}
}

func waitForObservation(t *testing.T, source *roomGo2Observations) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		source.mu.Lock()
		n := len(source.waiting)
		source.mu.Unlock()
		if n == 1 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("MCP read did not await an active source")
}

func TestRoomGo2ObservationBatteryMCP(t *testing.T) {
	store, cfg := roomRecordingFixture(t)
	conn := &roomRecordingConn{t: t, cfg: cfg}
	server := &Server{Store: store, Conn: conn}
	session, _ := testMCPSession(t, server)
	result := make(chan *sdk.CallToolResult, 1)
	go func() {
		out, _ := session.CallTool(t.Context(), &sdk.CallToolParams{Name: "room_go2_battery", Arguments: map[string]string{"serial": "GO2ONE"}})
		result <- out
	}()
	waitForObservation(t, &server.roomReads)
	listen := server.roomReads.listen("GO2ONE", cfg.Room+"/"+cfg.Model, cfg.Digest)
	battery := func(n int, at time.Time) *pb.UnitreeTopicMessage {
		return &pb.UnitreeTopicMessage{Topic: sitenav.JointTopic, ReceivedUnixNanos: at.UnixNano(),
			Data: []byte(fmt.Sprintf(`{"topic":"%s","data":{"bms_state":{"soc":%d,"secret":"omit"}}}`, sitenav.JointTopic, n))}
	}
	now := time.Now()
	server.roomReads.listen("OTHER", "", "")(battery(35, now), 0)
	listen(battery(34, now.Add(-time.Second)), 0)
	listen(battery(32, now.Add(time.Second)), 0)
	listen(battery(101, now), 0)
	listen(battery(0, now.Add(time.Hour)), time.Hour)
	out := <-result
	if out == nil || out.IsError || conn.reads != 0 {
		t.Fatal("MCP should read the existing stream only")
	}
	value := out.StructuredContent.(map[string]any)
	if len(value) != 3 || value["battery_percent"] != float64(0) || value["observed_at"] != roomClock(now) || value["serial"] != "GO2ONE" {
		t.Fatal(value)
	}
}

// Two synthetic floor scans with a remote wall, plus timestamped odometry.
func roomGo2DisplayFixture(t *testing.T, start time.Time, rounded bool) []*pb.UnitreeTopicMessage {
	t.Helper()
	var messages []*pb.UnitreeTopicMessage
	for i := 0; i < 2; i++ {
		at := start.Add(time.Duration(4+i*10) * time.Millisecond)
		pose := fmt.Sprintf(`{"topic":"%s","data":{"position":[0.25,0.25,0.3],"stamp":{"sec":%d,"nanosec":%d},"imu_state":{"quaternion":[1,0,0,0]}}}`, sitenav.PoseTopic, at.Unix(), at.Nanosecond())
		messages = append(messages, &pb.UnitreeTopicMessage{Topic: sitenav.PoseTopic, Data: []byte(pose), ReceivedUnixNanos: at.UnixNano()})
		at = at.Add(2 * time.Millisecond)
		stamp := fmt.Sprintf("%.6f", float64(at.UnixNano())/1e9)
		if rounded {
			stamp = fmt.Sprintf("%.6e", float64(at.UnixNano())/1e9)
		}
		// Floor and a remote wall voxel beyond the navigation sample radius.
		raw := make([]byte, 13*2048)
		for y := 24; y < 63; y++ {
			for x := 24; x < 63; x++ {
				raw[y*16+x/8] |= 1 << uint(7-x%8)
			}
		}
		x := 89 + i
		raw[12*2048+25*16+x/8] = 1 << uint(7-x%8)
		compressed := make([]byte, lz4.CompressBlockBound(len(raw)))
		n, err := lz4.CompressBlock(raw, compressed, nil)
		if err != nil || n == 0 {
			t.Fatalf("compress fixture: %v", err)
		}
		header := fmt.Sprintf(`{"topic":"%s","data":{"src_size":%d,"origin":[-4,-4,-0.1],"resolution":0.1,"frame_id":"odom","stamp":%s}}`, sitenav.CloudTopic, len(raw), stamp)
		payload := make([]byte, 4)
		binary.LittleEndian.PutUint16(payload, uint16(len(header)))
		payload = append(append(payload, header...), compressed[:n]...)
		messages = append(messages, &pb.UnitreeTopicMessage{Topic: sitenav.CloudTopic, Data: payload, Binary: true, ReceivedUnixNanos: at.UnixNano()})
	}
	return messages
}

func TestRoomGo2ObservationMCPScan(t *testing.T) {
	store, cfg := roomRecordingFixture(t)
	goal := roomGo2Target{"GO2ONE", cfg.Room, cfg.Model, cfg.Digest}
	conn := &roomRecordingConn{t: t, cfg: cfg}
	server := &Server{Store: store, Conn: conn}
	session, _ := testMCPSession(t, server)
	for _, timing := range []string{"arrival", "capture"} {
		result := make(chan *sdk.CallToolResult, 1)
		go func() {
			out, _ := session.CallTool(t.Context(), &sdk.CallToolParams{Name: "room_go2_scan", Arguments: goal})
			result <- out
		}()
		waitForObservation(t, &server.roomReads)
		start := time.Now()
		packets := roomGo2DisplayFixture(t, start, timing == "arrival")
		wrong := server.roomReads.listen(goal.Serial, goal.frame(), strings.Repeat("0", 64))
		listen := server.roomReads.listen(goal.Serial, goal.frame(), goal.Digest)
		for _, packet := range packets {
			wrong(packet, 0)
		}
		for _, packet := range packets {
			listen(packet, 0)
		}
		out := <-result
		if out == nil || out.IsError || conn.reads != 0 {
			t.Fatal("MCP read opened a new subscription")
		}
		v := out.StructuredContent.(map[string]any)
		if v["model3d"].(map[string]any)["sha256"] != go2Model.SHA256 || v["jointPose"] != nil {
			t.Fatal("scan must advertise the model without inventing joint measurements")
		}
		if v["serial"] != goal.Serial || v["frame"] != goal.frame() || v["room_sha256"] != goal.Digest || v["timing"] != timing {
			t.Fatal("missing matching scan", v["reason"], v["timing"])
		}
		if at := v["observed_at"].(float64); at < roomClock(start) || at > roomClock(time.Now().Add(50*time.Millisecond)) {
			t.Fatal("invalid receipt")
		}
		p := v["odometry"].(map[string]any)
		if p["x_m"] != .25 || p["y_m"] != .25 || p["heading_rad"] != 0.0 {
			t.Fatal("wrong origin", p)
		}
		data, err := base64.StdEncoding.DecodeString(v["points"].(string))
		if err != nil || len(data)%3 != 0 || len(data) > 300000 || !bytes.HasSuffix(data, []byte{223, 93, 152}) {
			t.Fatal("incorrect XYZ sampling", err, len(data))
		}
	}
}

func TestRoomGo2ObservationIsolationAndCancellation(t *testing.T) {
	var source roomGo2Observations
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	done := make(chan roomGo2Observation, 1)
	go func() { done <- source.read(ctx, "GO2ONE", "room/model", "digest") }()
	waitForObservation(t, &source)
	packets := roomGo2DisplayFixture(t, time.Now(), false)
	for _, send := range []twinrobot.RoomDisplayListener{
		source.listen("OTHER", "room/model", "digest"),
		source.listen("GO2ONE", "other/model", "digest"),
		source.listen("GO2ONE", "room/model", "other"),
	} {
		for _, p := range packets {
			send(p, 0)
		}
	}
	for i := 0; i < 2; i++ {
		send := source.listen("GO2ONE", "room/model", "digest")
		send(packets[i*2], 0)
		send(packets[i*2+1], 0)
	}
	if got := <-done; got.Status != "unavailable" || got.Inactive || got.Points != nil || got.Observed != 0 {
		t.Fatal("mixed independent sources", got.Status)
	}
	if len(source.waiting) != 0 {
		t.Fatal("canceled watcher was retained")
	}
	if got := source.read(ctx, "GO2ONE", "room/model", "digest"); got.Status != "unavailable" || !got.Inactive {
		t.Fatal("no feed must not be live")
	}
	points := make([]sitenav.Vertex, 200000)
	if data := encodeGo2DisplayPoints(points, sitenav.Point{}, 0); len(data) != 300000 {
		t.Fatal("unbounded scan", len(data))
	}
}
