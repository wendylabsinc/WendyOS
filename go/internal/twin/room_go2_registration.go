package twin

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/displayregistration"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

const displayOdometryTopic = "rt/utlidar/robot_pose"

type displaySample struct {
	roomGo2Pose
	at, received time.Time
}

type displayAnchor struct {
	frame, digest, method                   string
	room, odom                              roomGo2Pose
	aisle                                   *displayregistration.Aisle
	checked                                 time.Time
	leftStationary                          bool
	held                                    bool
	appearance                              []byte
	verifiedOdom                            roomGo2Pose
	sceneAt, timeOfSceneAttempt, mismatchAt time.Time
	driftSince                              time.Time
}

// The display transform belongs to this continuous subscription. It never enters
// the controller, navigation store, or a later odometry session.
type go2DisplayTrack struct {
	mu                 sync.Mutex
	serial             string
	ctx                context.Context
	cancel             context.CancelFunc
	lastRead           time.Time
	latest, stationary displaySample
	stationaryID       uuid.UUID
	anchor             *displayAnchor
	searchCandidate    *aisleSearchCandidate
	motion             displayMotion
}

func (s *Server) watchDisplayGo2(serial string) *go2DisplayTrack {
	s.displayMu.Lock()
	defer s.displayMu.Unlock()
	t := s.displayTrack
	if t == nil || t.ctx.Err() != nil || t.serial != serial {
		if t != nil {
			t.cancel()
		}
		parent := s.Context
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithCancel(parent)
		t = &go2DisplayTrack{serial: serial, ctx: ctx, cancel: cancel, lastRead: time.Now()}
		s.displayTrack = t
		go s.streamDisplayGo2(t)
	}
	t.mu.Lock()
	t.lastRead = time.Now()
	t.mu.Unlock()
	return t
}

func (s *Server) streamDisplayGo2(t *go2DisplayTrack) {
	defer t.cancel()
	stream, err := pb.NewWendyUnitreeRobotServiceClient(s.Conn).Stream(t.ctx, &pb.UnitreeStreamRequest{Serial: t.serial, Topics: []string{displayOdometryTopic, sitenav.PoseTopic}})
	if err != nil {
		return
	}
	// Close a stuck subscription and its transform even when Recv is blocked.
	timer := time.AfterFunc(5*time.Second, t.cancel)
	defer timer.Stop()
	for {
		m, err := stream.Recv()
		if err != nil {
			return
		}
		packet := m.GetTopic()
		s.capture.Topic(t.serial, packet)
		if packet == nil || (packet.Topic != displayOdometryTopic && packet.Topic != sitenav.PoseTopic) {
			continue
		}
		now := time.Now()
		t.mu.Lock()
		if packet.Topic == sitenav.PoseTopic {
			t.acceptMotion(packet, now)
		} else {
			t.accept(packet, now)
		}
		idle := now.Sub(t.lastRead) > time.Minute && (t.anchor == nil || t.anchor.aisle != nil)
		t.mu.Unlock()
		if idle {
			return
		}
		timer.Reset(5 * time.Second)
	}
}

func parseDisplayPose(packet *pb.UnitreeTopicMessage, now time.Time) (displaySample, bool) {
	var m struct {
		Data struct {
			Header struct {
				Frame string `json:"frame_id"`
				Stamp struct{ Sec, Nanosec int64 }
			}
			Pose struct {
				Position    *struct{ X, Y, Z *float64 }
				Orientation *struct{ X, Y, Z, W *float64 }
			}
		}
	}
	if len(packet.Data) > 16<<10 || json.Unmarshal(packet.Data, &m) != nil {
		return displaySample{}, false
	}
	h, p, q := m.Data.Header, m.Data.Pose.Position, m.Data.Pose.Orientation
	if h.Frame != "odom" || h.Stamp.Sec <= 0 || h.Stamp.Nanosec < 0 || h.Stamp.Nanosec >= 1e9 || p == nil || p.X == nil || p.Y == nil || p.Z == nil || q == nil || q.X == nil || q.Y == nil || q.Z == nil || q.W == nil {
		return displaySample{}, false
	}
	norm := *q.X**q.X + *q.Y**q.Y + *q.Z**q.Z + *q.W**q.W
	if math.Abs(norm-1) > .005 || math.Hypot(*p.X, *p.Y) > 10000 {
		return displaySample{}, false
	}
	at, received := time.Unix(h.Stamp.Sec, h.Stamp.Nanosec), time.Unix(0, packet.ReceivedUnixNanos)
	if !sitenav.Fresh(at, now) || !sitenav.Fresh(received, now) {
		return displaySample{}, false
	}
	yaw := math.Atan2(2*(*q.W**q.Z+*q.X**q.Y), norm-2*(*q.Y**q.Y+*q.Z**q.Z))
	return displaySample{roomGo2Pose{*p.X, *p.Y, yaw}, at, received}, true
}

func poseDifference(a, b roomGo2Pose) (float64, float64) {
	return math.Hypot(a.X-b.X, a.Y-b.Y), math.Abs(math.Remainder(a.Heading-b.Heading, 2*math.Pi))
}

func (t *go2DisplayTrack) accept(packet *pb.UnitreeTopicMessage, now time.Time) {
	p, ok := parseDisplayPose(packet, now)
	if !ok {
		t.latest = displaySample{}
		t.anchor = nil
		return
	}
	if a := t.anchor; a != nil && a.aisle != nil && !a.held {
		if !closeDisplayPose(a.odom, p.roomGo2Pose, .08, 8) {
			a.leftStationary = true
		}
		age := now.Sub(a.checked)
		if age >= aisleHintLifetime || (age >= aisleFixLifetime && a.leftStationary) {
			t.anchor = nil
		}
	}
	if !t.latest.at.IsZero() && p.at.Equal(t.latest.at) {
		return
	}
	dt := p.at.Sub(t.latest.at)
	distance, angle := poseDifference(p.roomGo2Pose, t.latest.roomGo2Pose)
	if a := t.anchor; a != nil && a.held && dt > 0 && (distance > .025+.15*dt.Seconds() || angle > .020+.2*dt.Seconds()) {
		t.anchor = nil
		t.searchCandidate = nil
	}
	if t.latest.at.IsZero() || dt <= 0 || dt > sitenav.MaxAge || p.received.Sub(t.latest.received) > sitenav.MaxAge || !p.received.After(t.latest.received) || distance > .15+1.2*dt.Seconds() || angle > .2+1.5*dt.Seconds() {
		t.anchor = nil
		t.searchCandidate = nil
		t.stationary = displaySample{}
	}
	distance, angle = poseDifference(p.roomGo2Pose, t.stationary.roomGo2Pose)
	if t.stationary.at.IsZero() || distance > .035 || angle > 3*math.Pi/180 {
		t.stationaryID, t.stationary = uuid.New(), p
	}
	t.latest = p
}

func (t *go2DisplayTrack) token(frame, digest string, now time.Time) string {
	if t.ctx.Err() != nil || !sitenav.Fresh(t.latest.at, now) || !sitenav.Fresh(t.latest.received, now) || t.latest.at.Sub(t.stationary.at) < time.Second {
		return ""
	}
	return uuid.NewSHA1(t.stationaryID, []byte(strings.ToLower(frame)+"/"+digest)).String()
}

func transformDisplayPose(room, odom, current roomGo2Pose) roomGo2Pose {
	dx, dy := current.X-odom.X, current.Y-odom.Y
	sin, cos := math.Sincos(room.Heading - odom.Heading)
	return roomGo2Pose{room.X + dx*cos - dy*sin, room.Y + dx*sin + dy*cos, math.Remainder(room.Heading+current.Heading-odom.Heading, 2*math.Pi)}
}

func (t *go2DisplayTrack) fill(out *roomGo2Reading, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out.SampleID = t.token(out.Frame, out.Digest, now)
	if t.projectDisplayPose(out, now) {
		t.anchor = nil
	}
}

// projectDisplayPose reads the current transform under t.mu and only writes
// to out. Only the interactive viewer issues sample IDs or drops an anchor
// when the measured position has left the selected aisle.
func (t *go2DisplayTrack) projectDisplayPose(out *roomGo2Reading, now time.Time) (outsideAisle bool) {
	if t.ctx.Err() != nil || !sitenav.Fresh(t.latest.at, now) || !sitenav.Fresh(t.latest.received, now) {
		return
	}
	ref := t.latest.roomGo2Pose
	out.OdomReference = &ref
	a := t.anchor
	if a == nil && out.Pose == nil {
		out.TrackingState = "reacquiring"
	}
	if out.Pose != nil || a == nil || !strings.EqualFold(out.Frame, a.frame) || out.Digest != a.digest {
		return
	}
	p := transformDisplayPose(a.room, a.odom, t.latest.roomGo2Pose)
	if out.Expires == 0 && !a.held {
		observed := t.latest.at
		if t.latest.received.Before(observed) {
			observed = t.latest.received
		}
		out.Observed = float64(observed.UnixMilli()) / 1000
		out.Expires = float64(observed.Add(4*time.Second).UnixMilli()) / 1000
	}
	if a.held {
		if !t.lockEvidence(now) || now.Sub(a.sceneAt) >= sceneGrace ||
			(!closeDisplayPose(a.verifiedOdom, t.latest.roomGo2Pose, .07, 3) && (a.driftSince.IsZero() || now.Sub(a.driftSince) > 8*time.Second)) {
			out.TrackingState = "reacquiring"
			out.Reason = "Waiting for fresh stationary Go2 sensor readings."
			return
		}
		stamp := t.latest.at
		for _, observed := range []time.Time{t.latest.received, t.motion.at, t.motion.received} {
			if observed.Before(stamp) {
				stamp = observed
			}
		}
		p = a.room
		out.Status, out.Pose, out.Method, out.Reason = "located", &p, a.method, ""
		out.TrackingState = "stationary_locked"
		out.Observed = float64(stamp.UnixMilli()) / 1000
		out.Expires = float64(stamp.Add(4*time.Second).UnixMilli()) / 1000
		out.Registered = float64(a.checked.UnixMilli()) / 1000
		return
	}
	if a.aisle != nil {
		if !insideTrackedAisle(p, *a.aisle) {
			return true
		}
		out.Registered = float64(a.checked.UnixMilli()) / 1000
		out.RegistrationExpires = float64(a.checked.Add(aisleFixLifetime).UnixMilli()) / 1000
		if now.Sub(a.checked) >= aisleFixLifetime {
			out.Reason = "Waiting for a fresh LiDAR measurement in the selected aisle."
			return
		}
		out.Expires = min(out.Expires, out.RegistrationExpires)
		delta, turn := poseDifference(t.latest.roomGo2Pose, a.odom)
		if delta < .04 {
			if turn > 3*math.Pi/180 {
				out.Reason = "Waiting for a new LiDAR measurement of the Go2 heading."
				return
			}
			// In-place odometry drift is indistinguishable from a small turn.
			// Retain the directly measured room heading until LiDAR confirms it.
			p = a.room
		}
	}
	out.Status, out.Method, out.Pose, out.Reason = "located", a.method, &p, ""
	out.Expires = min(out.Expires, float64(t.latest.at.Add(4*time.Second).UnixMilli())/1000)
	return false
}

type displayRegistration struct {
	Serial   string   `json:"serial"`
	Frame    string   `json:"frame"`
	Digest   string   `json:"room_sha256"`
	SampleID string   `json:"odometry_sample_id"`
	X        *float64 `json:"x_m"`
	Y        *float64 `json:"y_m"`
	Heading  *float64 `json:"heading_rad"`
	// For a registration computed outside the viewer, bind the solution to
	// the robot pose measured in the same LiDAR odometry frame as the map.
	MeasuredAt *roomGo2Pose               `json:"reference_odometry,omitempty"`
	Aisle      *displayregistration.Aisle `json:"aisle,omitempty"`
}

func (s *Server) registerDisplayGo2(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	fail := func(code int, reason string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "unavailable", "reason": reason})
	}
	var q displayRegistration
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&q) != nil || q.X == nil || q.Y == nil || q.Heading == nil || q.SampleID == "" || math.Hypot(*q.X, *q.Y) > 1500 || math.Abs(*q.Heading) > math.Pi {
		fail(400, "Invalid map position or heading.")
		return
	}
	if q.Aisle != nil && (!q.Aisle.Valid() || q.MeasuredAt != nil) {
		fail(400, "Invalid aisle registration.")
		return
	}
	if err := s.Store.matchesPoseRoom(r.PathValue("id"), q.Frame, q.Digest); err != nil {
		fail(409, "The saved scan has changed.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	robot, err := s.connectedGo2(ctx)
	if err != nil || robot.Serial != q.Serial {
		fail(409, "The paired Go2 has changed.")
		return
	}
	t := s.watchDisplayGo2(q.Serial)
	target := roomGo2Pose{*q.X, *q.Y, *q.Heading}
	var measured, referenceOdom roomGo2Pose
	var measuredAt time.Time
	var search *aisleSearch
	if q.Aisle != nil {
		room, err := s.Store.Frame(q.Frame)
		if err != nil || room.LocalizationGeometry == nil || !strings.EqualFold(q.Frame, room.LocalizationGeometry.Frame) || !matchesAisleGeometry(room.LocalizationGeometry, *q.Aisle) {
			fail(409, "The selected aisle does not match the saved room surfaces.")
			return
		}
		t.mu.Lock()
		token := t.token(q.Frame, q.Digest, time.Now())
		t.mu.Unlock()
		if token != q.SampleID {
			fail(409, "The Go2 moved or odometry restarted. Read its current position again.")
			return
		}
		reading, err := twinrobot.ReadGo2Sensors(ctx, s.Conn, q.Serial, nil, s.capture)
		var ok bool
		if err == nil {
			measured, ok = fitDisplayAisle(reading, *q.Aisle)
		}
		if !ok {
			fail(409, "The current stationary LiDAR map does not resolve the selected aisle.")
			return
		}
		if !closeDisplayPose(target, measured, .55, 8) {
			fail(409, "The current LiDAR estimate disagrees with the supplied room pose.")
			return
		}
		witness := observedScene(ctx, reading)
		if !matchScene(witness, witness) {
			fail(409, "The onboard camera does not have a fresh, distinctive view of the selected aisle.")
			return
		}
		search = &aisleSearch{Serial: q.Serial, Frame: q.Frame, Digest: q.Digest, Profile: *q.Aisle, Reference: target, Appearance: witness}
		referenceOdom, measuredAt = displayScanOdometry(reading), reading.DisplayObserved
		if err := s.Store.matchesPoseRoom(r.PathValue("id"), q.Frame, q.Digest); err != nil {
			fail(409, "The saved scan has changed.")
			return
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if q.SampleID != t.token(q.Frame, q.Digest, time.Now()) {
		fail(409, "The Go2 moved or odometry restarted. Pick its position again.")
		return
	}
	method, reference := "operator_odometry", t.latest.roomGo2Pose
	if q.MeasuredAt != nil {
		distance, angle := poseDifference(t.latest.roomGo2Pose, *q.MeasuredAt)
		if distance > .08 || angle > 5*math.Pi/180 {
			fail(409, "The Go2 moved since the registration measurement.")
			return
		}
		method, reference = "assisted_lidar_odometry", *q.MeasuredAt
	}
	if q.Aisle != nil {
		if !sitenav.Fresh(measuredAt, time.Now()) || !closeDisplayPose(referenceOdom, t.latest.roomGo2Pose, .08, 5) {
			fail(409, "The Go2 moved since the LiDAR measurement.")
			return
		}
		target, reference, method = measured, referenceOdom, "assisted_lidar_odometry"
	}
	if err := s.Store.saveAisleSearch(q.Frame, q.Serial, search); err != nil {
		fail(500, "Could not save the selected Go2 search area.")
		return
	}
	t.searchCandidate = nil
	t.anchor = &displayAnchor{frame: q.Frame, digest: q.Digest, method: method, room: target, odom: reference, aisle: q.Aisle, checked: measuredAt}
	if search != nil {
		t.lockStationary(search.Appearance, time.Now())
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "registered", "method": method})
}
