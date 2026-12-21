package twin

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/displayregistration"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func capabilityRoom(t *testing.T) (*Store, string, string) {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	saved := room()
	saved.Model = []byte("PK\x03\x04model")
	if _, err := store.Put(saved); err != nil {
		t.Fatal(err)
	}
	frame, digest, err := store.poseRoomIdentity(saved.Site.ID)
	if err != nil {
		t.Fatal(err)
	}
	return store, frame, digest
}

func checkRobotPosition(t *testing.T, item robotReading, digest string, x, y, heading float64, observed int64) {
	t.Helper()
	e := item.entity()
	if !e.Online || e.UpdatedAt == nil || len(e.Capabilities) != 6 {
		t.Fatalf("missing position: %+v", e)
	}
	for key, v := range map[string]any{"mapFrame": digest, "positionX": x, "positionY": y, "heading": heading, "positionAt": observed} {
		property, ok := e.Capabilities[key]
		if !ok || property.Writable || property.Value != v {
			t.Fatalf("%s=%+v, expected %v", key, property, v)
		}
		if key != "mapFrame" && (property.Type != "number" || property.Unit == "" || property.Min >= property.Max) {
			t.Fatalf("unbounded reading %+v", property)
		}
	}
}

func TestTwinRobotCapabilityGo2Pose(t *testing.T) {
	store, frame, digest := capabilityRoom(t)
	stamp := time.Now().Add(-80 * time.Millisecond)
	age := 80.
	state := twinrobot.SiteRobotSnapshot{Frame: frame, Pose: true, Aligned: true, ScanReady: true, IdleMeasurementsReady: true,
		PoseCaptureAgeMS: &age, PoseReceivedAgeMS: &age, ScanAgeMS: &age, PoseCapturedUnixNanos: stamp.UnixNano(), X: 1, Z: -2, Yaw: 1.75}
	state.JointsAtUnixNanos = stamp.UnixNano()
	state.Joints = make([]float64, 12)
	state.Joints[11] = -1.8
	robot := &commandRobot{state: state}
	session := &robotSession{serial: "GO2ONE", robot: robot, lastActivity: stamp}
	server := Server{Store: store, observers: map[string]*robotSession{"GO2ONE": session}}
	paired := &pb.UnitreeRobot{Serial: "GO2ONE", Name: "Atlas", Paired: true, Connected: true}
	read := func() robotReading { return server.go2Reading(paired, time.Now().UnixMilli()) }
	row := read().entity()
	if row.Model3D != go2Model || row.JointPose == nil || row.JointPose.ObservedAt != stamp.UnixMilli() || row.JointPose.Positions[11] != -1.8 {
		t.Fatal("missing measured Go2 leg positions")
	}
	checkRobotPosition(t, read(), digest, 1, 2, 1.75, stamp.UnixMilli())
	for name, change := range map[string]func(*twinrobot.SiteRobotSnapshot){
		"stale capture": func(s *twinrobot.SiteRobotSnapshot) {
			s.PoseCapturedUnixNanos = time.Now().Add(-time.Second).UnixNano()
		},
		"future capture":   func(s *twinrobot.SiteRobotSnapshot) { s.PoseCapturedUnixNanos = time.Now().Add(time.Hour).UnixNano() },
		"invalid heading":  func(s *twinrobot.SiteRobotSnapshot) { s.Yaw = math.NaN() },
		"another revision": func(s *twinrobot.SiteRobotSnapshot) { s.Frame = frame + "x" },
		"raw odometry":     func(s *twinrobot.SiteRobotSnapshot) { s.Aligned = false },
		"uncertain time":   func(s *twinrobot.SiteRobotSnapshot) { s.UsingArrivalTiming = true },
		"stale scan":       func(s *twinrobot.SiteRobotSnapshot) { s.ScanAgeMS = nil },
		"disconnected":     func(s *twinrobot.SiteRobotSnapshot) { s.Disconnected = true },
	} {
		robot.state = state
		change(&robot.state)
		if r := read(); r.frame != "" || len(r.entity().Capabilities) != 1 {
			t.Errorf("%s leaked a pose %+v", name, r)
		}
	}
	if !session.lastActivity.Equal(stamp) || len(robot.commands) > 0 {
		t.Fatal("extended an operator lease or sent a command")
	}
}

func TestTwinRobotCapabilityPassiveGo2Viewer(t *testing.T) {
	store, frame, digest := capabilityRoom(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	now := time.Now()
	pose := roomGo2Pose{X: 1, Y: 2, Heading: -.8}
	feed := &roomGo2Feed{ctx: ctx, frame: frame, digest: digest, track: &go2DisplayTrack{ctx: ctx, serial: "GO2ONE"}, lastRead: now.Add(-time.Second),
		latest: roomGo2Reading{Status: "located", Serial: "GO2ONE", Frame: frame, Digest: digest, Pose: &pose,
			Observed: float64(now.UnixMilli()) / 1000, Expires: float64(now.Add(time.Second).UnixMilli()) / 1000}}
	server := Server{Store: store, roomFeeds: map[string]*roomGo2Feed{"site": feed}}
	read := func(serial string) robotReading {
		return server.go2Reading(&pb.UnitreeRobot{Serial: serial, Paired: true, Connected: true}, time.Now().UnixMilli())
	}
	checkRobotPosition(t, read("GO2ONE"), digest, 1, 2, -.8, now.UnixMilli())
	if !feed.lastRead.Equal(now.Add(-time.Second)) || read("OTHER").frame != "" {
		t.Fatal("extended or borrowed another observer")
	}
	server.roomFeeds["duplicate"] = &roomGo2Feed{ctx: ctx, track: feed.track, frame: frame, digest: digest, latest: feed.latest}
	if read("GO2ONE").frame != "" {
		t.Fatal("ambiguous room fixes should be withheld")
	}
	delete(server.roomFeeds, "duplicate")
	feed.latest.Digest = strings.Repeat("b", 64)
	if read("GO2ONE").frame != "" {
		t.Fatal("accepted a different room scan")
	}
	feed.latest.Digest = digest
	cancel()
	if read("GO2ONE").frame != "" {
		t.Fatal("presented a retired observation")
	}
}

func TestTwinRobotCapabilityRegisteredGo2(t *testing.T) {
	store, frame, digest := capabilityRoom(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	now := time.Now()
	observed := now.Add(-80 * time.Millisecond)
	lease := now.Add(-time.Second)
	anchor := &displayAnchor{frame: frame, digest: digest, method: "operator_odometry", room: roomGo2Pose{1, 2, 0}}
	track := &go2DisplayTrack{ctx: ctx, serial: "GO2ONE", anchor: anchor, lastRead: lease,
		latest: displaySample{at: observed, received: now, roomGo2Pose: roomGo2Pose{.5, 0, .3}}}
	feed := &roomGo2Feed{ctx: ctx, frame: frame, digest: digest, track: track, lastRead: lease}
	feed.latest = feed.empty("no direct LiDAR pose")
	// A later sensor read must not advance the time of the registered pose.
	feed.latest.Observed, feed.latest.Expires = float64(now.UnixMilli())/1000, float64(now.UnixMilli())/1000+4
	server := Server{Store: store, roomFeeds: map[string]*roomGo2Feed{"site": feed}}
	read := func() robotReading {
		return server.go2Reading(&pb.UnitreeRobot{Serial: track.serial, Paired: true, Connected: true}, time.Now().UnixMilli())
	}
	checkRobotPosition(t, read(), digest, 1.5, 2, .3, observed.UnixMilli())
	robot := &commandRobot{state: twinrobot.SiteRobotSnapshot{Frame: frame, Aligned: true}}
	server.observers = map[string]*robotSession{track.serial: {serial: track.serial, robot: robot, lastActivity: lease}}
	checkRobotPosition(t, read(), digest, 1.5, 2, .3, observed.UnixMilli())
	robot.state.Frame = frame + "2"
	if read().frame != "" {
		t.Fatal("borrowed a position from another observer frame")
	}
	robot.state.Frame, robot.state.Disconnected = frame, true
	if item := read(); item.frame != "" || !item.online || item.status != "Connected" {
		t.Fatal("a dead observer must neither hide the connection nor reuse its display registration", item)
	}
	if item := server.go2Reading(&pb.UnitreeRobot{Serial: track.serial, Paired: true}, time.Now().UnixMilli()); item.online || item.frame != "" {
		t.Fatal("an offline pairing borrowed the display track", item)
	}
	robot.state = twinrobot.SiteRobotSnapshot{}
	anchor.digest = strings.Repeat("c", 64)
	if read().frame != "" {
		t.Fatal("borrowed another scan's registration")
	}
	feed.digest, feed.latest.Digest = anchor.digest, anchor.digest
	if read().frame != "" {
		t.Fatal("replayed a matching registration and feed for an obsolete room scan")
	}
	feed.digest, feed.latest.Digest = digest, digest
	anchor.digest = digest
	track.latest.at = now.Add(-time.Second)
	if read().frame != "" {
		t.Fatal("new feed timestamp hid stale odometry")
	}
	track.latest.at = observed
	track.latest.received = now.Add(time.Second)
	if read().frame != "" {
		t.Fatal("accepted future receipt")
	}
	track.latest.received = now
	anchor.aisle = &displayregistration.Aisle{Heading: 0, WallSide: -.5, CupboardSide: -.2, CupboardStart: 0, CounterSide: .4, CounterEnd: -.1}
	anchor.checked = now
	if read().frame != "" || track.anchor != anchor {
		t.Fatal("an out-of-aisle reading was accepted or invalidated the operator's anchor")
	}
	interactive := feed.empty("")
	viewer := &go2DisplayTrack{ctx: ctx, anchor: anchor, latest: track.latest, stationary: track.latest}
	viewer.fill(&interactive, now)
	if viewer.anchor != nil {
		t.Fatal("interactive viewer must still retire an out-of-aisle anchor")
	}
	anchor.room, anchor.odom = roomGo2Pose{-1.2, 0, 0}, track.latest.roomGo2Pose
	checkRobotPosition(t, read(), digest, -1.2, 0, 0, observed.UnixMilli())
	anchor.checked = now.Add(-aisleFixLifetime)
	if read().frame != "" {
		t.Fatal("used expired aisle fix")
	}
	anchor.held, anchor.sceneAt, anchor.verifiedOdom = true, now, anchor.odom
	motionAt := now.Add(-120 * time.Millisecond)
	track.motion = displayMotion{at: motionAt, received: now, quietSince: lease, quiet: true}
	checkRobotPosition(t, read(), digest, -1.2, 0, 0, motionAt.UnixMilli())
	robot.state.Moving = true
	if read().frame != "" {
		t.Fatal("reported stationary despite observer motion")
	}
	robot.state.Moving = false
	track.motion.at = lease
	if read().frame != "" {
		t.Fatal("used stale stationary motion evidence")
	}
	track.motion.at = motionAt
	anchor.sceneAt = now.Add(-sceneGrace)
	if read().frame != "" {
		t.Fatal("used expired stationary scene")
	}
	anchor.sceneAt, anchor.mismatchAt = now, now
	if read().frame != "" {
		t.Fatal("used contradictory scene evidence")
	}
	anchor.mismatchAt = time.Time{}
	if got := feed.passivePosition(now, false); got.SampleID != "" || got.Pose == nil || got.TrackingState != "stationary_locked" {
		t.Fatal("passive projection minted a registration token or lost the stationary lock", got)
	}
	cancel()
	if read().frame != "" || track.anchor != anchor || !track.lastRead.Equal(lease) || !feed.lastRead.Equal(lease) ||
		!server.observers[track.serial].lastActivity.Equal(lease) || len(robot.commands) != 0 || feed.latest.Pose != nil {
		t.Fatal("observation touched live sessions or returned a retired fix")
	}
}

func TestTwinRobotCapabilityG1Pose(t *testing.T) {
	store, frame, digest := capabilityRoom(t)
	id, revision, _ := strings.Cut(frame, "/")
	for _, test := range []struct {
		name             string
		online, position bool
	}{
		{"live", true, true}, {"standalone", true, true}, {"held", true, false}, {"expired", false, false}, {"offline", false, false},
		{"old localizer", false, false}, {"mapper inactive", false, false}, {"odometry lost", true, false},
		{"epoch mismatch", true, false}, {"another room", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := "/v1/console/g1-pose"
			if test.name == "standalone" {
				path = "/pose"
			}
			pose, mapper := g1StateFixture()
			pose.SiteID, pose.Revision, pose.SHA = id, revision, digest
			pose.Pose.Yaw = .3
			stamp := time.Now().UnixMilli() - 50
			switch test.name {
			case "held":
				pose.Held = true
			case "expired":
				stamp -= 2000
			case "offline":
				pose.Connected = false
			case "epoch mismatch":
				mapper.Epoch = "new"
			case "odometry lost":
				mapper.Lost = true
			case "another room":
				pose.SHA = strings.Repeat("b", 64)
			}
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					t.Errorf("mutation: %s", r.Method)
					w.WriteHeader(403)
					return
				}
				switch r.URL.Path {
				case path + "/observation":
					if test.name == "old localizer" {
						w.WriteHeader(404)
						return
					}
					_ = json.NewEncoder(w).Encode(struct {
						g1Pose
						ObservedAt int64 `json:"observed_at_ms"`
					}{pose, stamp})
				case "/state":
					if test.name == "mapper inactive" {
						http.Error(w, "private mapper details", 503)
						return
					}
					if test.name == "live" {
						q := make([]float64, 29)
						q[0], q[12], q[28] = -.4, .1, .3
						_ = json.NewEncoder(w).Encode(struct {
							g1MapperState
							Joints jointPose `json:"jointPose"`
						}{mapper, jointPose{stamp, q}})
					} else {
						_ = json.NewEncoder(w).Encode(mapper)
					}
				default:
					t.Errorf("unexpected request %q", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer endpoint.Close()
			controller, err := NewG1Controller(G1Config{PoseURL: endpoint.URL + path, MapperURL: endpoint.URL})
			if err != nil {
				t.Fatal(err)
			}
			srv := &Server{G1: controller, Store: store}
			rows, err := srv.robotReadings(t.Context())
			if err != nil || len(rows) != 1 {
				t.Fatalf("missing mapper: %v %v", rows, err)
			}
			got := rows[0]
			row := got.entity()
			if row.Model3D != g1Model || (row.JointPose != nil) != (test.name == "live") {
				t.Fatal("wrong G1 display data", row)
			}
			if j := row.JointPose; j != nil && (j.ObservedAt != stamp || j.Positions[0] != -.4 || j.Positions[12] != .1 || j.Positions[28] != .3) {
				t.Fatal("wrong G1 motor order")
			}
			if got.id != "g1-mapper" || got.online != test.online || (got.frame != "") != test.position || strings.Contains(got.status, "private") {
				t.Fatalf("%+v", got)
			}
			if test.position {
				checkRobotPosition(t, got, digest, 1, 2, .3, stamp)
			}
			if !got.online && got.updatedAt != 0 {
				t.Fatal("fabricated a live observation")
			}
			if test.name == "mapper inactive" && got.status != "Mapper unavailable" {
				t.Fatal(got)
			}
			if controller.active != nil || len(controller.runs) > 0 || controller.recovering {
				t.Fatal("started mapper operations")
			}
		})
	}
}
