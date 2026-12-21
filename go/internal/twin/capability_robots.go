package twin

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

type robotReading struct {
	joints           *jointPose
	id, name, status string
	online           bool
	updatedAt        int64
	frame            string
	pose             roomGo2Pose
	positionAt       int64
	expiresAt        int64
}

// New measurements of an unchanged state refresh the heartbeat without
// waking every viewer. Removing an expired pose is a change.
func sameRobotState(a, b robotReading) bool {
	a.updatedAt, a.positionAt, b.updatedAt, b.positionAt = 0, 0, 0, 0
	a.expiresAt, b.expiresAt = 0, 0
	// Deliver a new encoder sample even if the robot is standing still.
	if a.joints != nil && b.joints != nil && a.joints.ObservedAt == b.joints.ObservedAt && slices.Equal(a.joints.Positions, b.joints.Positions) {
		a.joints, b.joints = nil, nil
	}
	return a == b
}

func (r *robotReading) position(digest string, pose roomGo2Pose, at, expires int64) {
	if !(math.Abs(pose.X) < 10000 && math.Abs(pose.Y) < 10000 && math.Abs(pose.Heading) <= math.Pi) {
		return
	}
	r.frame, r.pose, r.positionAt, r.expiresAt = digest, pose, at, expires
	r.updatedAt = max(r.updatedAt, at)
}

// The two sources are sampled in parallel. One may expire while waiting
// for the other. The G1 online signal comes from live mapper frames, while
// Go2 connectivity is independent of the optional room observation.
func (r *robotReading) expire() {
	r.joints = nil
	r.frame, r.pose, r.positionAt, r.expiresAt = "", roomGo2Pose{}, 0, 0
	if r.id == "g1-mapper" {
		r.online, r.updatedAt, r.status = false, 0, "Waiting for live G1 observations"
	}
}

func (s *Server) robotReadings(ctx context.Context) ([]robotReading, error) {
	rows := []robotReading{}
	var g1 chan robotReading
	if s.G1 != nil {
		g1 = make(chan robotReading, 1)
		go func() { g1 <- s.g1Reading(ctx) }()
	}
	var paired []*pb.UnitreeRobot
	if s.Conn != nil {
		list, err := pb.NewWendyUnitreeServiceClient(s.Conn).ListUnitreePairings(ctx, &pb.ListUnitreePairingsRequest{})
		if err != nil && g1 == nil {
			return nil, err
		}
		paired = list.GetRobots()
	}
	observed := time.Now().UnixMilli()
	if g1 != nil {
		rows = append(rows, <-g1)
	}
	for _, robot := range paired {
		if !robot.GetPaired() || !unitree.ValidSerial(robot.GetSerial()) {
			continue
		}
		if len(rows) >= 64 {
			return nil, errors.New("too many robot entities")
		}
		rows = append(rows, s.go2Reading(robot, observed))
	}
	slices.SortFunc(rows, func(a, b robotReading) int { return cmp.Compare(a.id, b.id) })
	for i := 1; i < len(rows); i++ {
		if rows[i-1].id == rows[i].id {
			return nil, errors.New("ambiguous robot identity")
		}
	}
	return rows, nil
}

func go2Entity(serial string) string {
	hash := sha256.Sum256([]byte(serial))
	return "go2-" + hex.EncodeToString(hash[:12])
}

func (s *Server) go2Reading(robot *pb.UnitreeRobot, observed int64) robotReading {
	serial := robot.GetSerial()
	name := strings.TrimSpace(robot.GetName())
	if name == "" || !utf8.ValidString(name) || len(utf16.Encode([]rune(name))) > 96 || strings.ContainsFunc(name, func(c rune) bool { return !unicode.IsPrint(c) }) {
		name = "Unitree Go2"
	}
	out := robotReading{id: go2Entity(serial), name: name, online: robot.GetConnected(), updatedAt: observed, status: "Offline"}
	if !out.online {
		return out
	}
	out.status = "Connected"
	s.mu.Lock()
	session := s.observers[serial]
	s.mu.Unlock()
	var state twinrobot.SiteRobotSnapshot
	if session != nil {
		// Status reads the existing observer without a poll or lease renewal.
		state = session.robot.Status()
		if state.Disconnected {
			// A stopped controller cannot supply a position or validate an
			// old registration. The agent still owns the live pairing status.
			return out
		}
		if state.Moving {
			out.status = "Moving"
		}
		s.observerGo2Position(state, &out)
	}
	if out.frame == "" {
		s.readGo2Feed(serial, state.Frame, state.Moving, &out)
	}
	return out
}

func (s *Server) observerGo2Position(state twinrobot.SiteRobotSnapshot, out *robotReading) {
	id, _, _ := strings.Cut(state.Frame, "/")
	if s.Store == nil || !validID(id) || !state.Pose || !state.Aligned {
		return
	}
	frame, digest, err := s.Store.poseRoomIdentity(id)
	if err != nil {
		return
	}
	now := time.Now()
	at := time.Unix(0, state.PoseCapturedUnixNanos)
	if at.After(now) || now.Sub(at) >= sitenav.MaxAge {
		return
	}
	measured := roomGo2Reading{Lidar: state.ScanReady, Odometry: state.Pose, Expires: float64(at.Add(sitenav.MaxAge).UnixMilli()) / 1000}
	measured.mapPose(state, frame, digest, now)
	if measured.Pose != nil {
		out.joints = snapshotJoints(state, now)
		out.position(digest, *measured.Pose, at.UnixMilli(), int64(measured.Expires*1000))
	}
}

// A viewer can own a measured room feed without operating the robot. Never
// open, refresh or extend a feed for a capabilities read.
func (s *Server) readGo2Feed(serial, frame string, moving bool, out *robotReading) {
	if s.Store == nil {
		return
	}
	s.roomFeedMu.Lock()
	var feeds []*roomGo2Feed
	for _, f := range s.roomFeeds {
		if f.track.serial == serial && (frame == "" || strings.EqualFold(f.frame, frame)) {
			feeds = append(feeds, f)
		}
	}
	s.roomFeedMu.Unlock()
	var current roomGo2Reading
	var source *roomGo2Feed
	for _, f := range feeds {
		now := time.Now()
		sample := f.passivePosition(now, moving)
		if !freshFeedPosition(sample, now) {
			continue
		}
		if source != nil {
			return // Multiple room fixes for this robot are ambiguous.
		}
		source, current = f, sample
	}
	id, _, _ := strings.Cut(current.Frame, "/")
	if source == nil || s.Store.matchesPoseRoom(id, current.Frame, current.Digest) != nil ||
		source.ctx.Err() != nil || !freshFeedPosition(current, time.Now()) {
		return
	}
	at := int64(math.Round(current.Observed * 1000))
	out.joints = s.roomReads.readJoints(serial, current.Frame, current.Digest, twinrobot.SiteRobotSnapshot{})
	out.position(current.Digest, *current.Pose, at, min(at+sitenav.MaxAge.Milliseconds(), int64(current.Expires*1000)))
}

func freshFeedPosition(sample roomGo2Reading, now time.Time) bool {
	at := float64(now.UnixMilli()) / 1000
	return sample.Status == "located" && sample.Pose != nil && sample.Observed <= at &&
		at-sample.Observed < sitenav.MaxAge.Seconds() && at < sample.Expires
}

// Use the room's existing registration without requesting a new measurement,
// issuing a sample token, updating the anchor or reading a camera. Project
// onto a fresh output so the timestamp comes from the actual odometry.
func (f *roomGo2Feed) passivePosition(now time.Time, moving bool) roomGo2Reading {
	if f.ctx.Err() != nil || f.track.ctx.Err() != nil {
		return roomGo2Reading{}
	}
	f.mu.Lock()
	sample := f.latest
	f.mu.Unlock()
	t := f.track
	if sample.Serial != t.serial || !strings.EqualFold(sample.Frame, f.frame) || sample.Digest != f.digest {
		return roomGo2Reading{}
	}
	if freshFeedPosition(sample, now) {
		return sample
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	a := t.anchor
	if a == nil || t.latest.at.After(now) || t.latest.received.After(now) || a.checked.After(now) {
		return roomGo2Reading{}
	}
	if a.held && (moving || t.motion.at.After(now) || t.motion.received.After(now) || a.sceneAt.After(now) ||
		!a.mismatchAt.IsZero() || !a.driftSince.IsZero()) {
		return roomGo2Reading{}
	}
	projected := roomGo2Reading{Serial: sample.Serial, Source: sample.Source, Paired: sample.Paired, Frame: f.frame, Digest: f.digest}
	t.projectDisplayPose(&projected, now)
	if a.held {
		projected.Expires = min(projected.Expires, float64(a.sceneAt.Add(sceneGrace).UnixMilli())/1000)
	}
	return projected
}

func (s *Server) g1Reading(ctx context.Context) robotReading {
	// Older localizers record room sweeps on /pose. Never fall back to it.
	out := robotReading{id: "g1-mapper", name: "Unitree G1", status: "G1 observation unavailable"}
	var sample struct {
		g1Pose
		ObservedAt int64 `json:"observed_at_ms"`
	}
	c := s.G1
	if c.call(ctx, "pose", c.posePath("/pose/observation", "/v1/console/g1-pose/observation"), nil, &sample) != nil ||
		sample.Schema != "wendy.g1-site-pose.v1" {
		return out
	}
	out.status = "Waiting for live G1 observations"
	if !sample.Connected {
		return out
	}
	var display struct {
		g1MapperState
		JointPose json.RawMessage `json:"jointPose"`
	}
	if c.call(ctx, "mapper", "/state", nil, &display) != nil {
		out.status = "Mapper unavailable"
		return out
	}
	now := time.Now().UnixMilli()
	mapper := display.g1MapperState
	expires := sample.ObservedAt + 1600 // MAX_AGE in g1_site_localization.py
	if sample.ObservedAt <= 0 || sample.ObservedAt > now || now >= expires {
		return out
	}
	out.online, out.updatedAt, out.expiresAt = true, sample.ObservedAt, expires
	out.status = "Connected"
	if mapper.Lost || !mapper.Calibrated || mapper.NotReady != "" || mapper.HaltReason != "" {
		out.status = "Mapper not ready"
		return out
	}
	if mapper.Mode == "idle" {
		out.status = "Idle"
	}
	frame := sample.SiteID + "/" + sample.Revision
	if s.Store == nil || !validID(sample.Revision) ||
		g1Readiness(sample.g1Pose, mapper, sample.SiteID, sample.Revision, sample.SHA, false) != nil ||
		s.Store.matchesPoseRoom(sample.SiteID, frame, sample.SHA) != nil {
		return out
	}
	out.joints = g1Joints(display.JointPose, time.Now())
	out.position(sample.SHA, roomGo2Pose{sample.Pose.X, sample.Pose.Y, sample.Pose.Yaw}, sample.ObservedAt, expires)
	return out
}
