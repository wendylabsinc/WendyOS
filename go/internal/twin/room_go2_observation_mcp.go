package twin

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

type roomGo2Target struct {
	Serial   string `json:"serial"`
	Room     string `json:"room_id"`
	Revision string `json:"model_revision"`
	Digest   string `json:"room_sha256"`
}

func (t roomGo2Target) frame() string { return t.Room + "/" + t.Revision }

type roomGo2Pair struct {
	Serial    string `json:"serial"`
	Name      string `json:"name"`
	Connected bool   `json:"connected"`
}

type roomGo2Pairs struct {
	Robots []roomGo2Pair `json:"robots"`
}

// These response types deliberately exclude history, registration tokens,
// controller fields, camera frames, network addresses and unfiltered topics.
type roomGo2Observation struct {
	Model3D   *robotModel  `json:"model3d,omitempty"`
	JointPose *jointPose   `json:"jointPose,omitempty"`
	Status    string       `json:"status,omitempty"`
	Pairing   string       `json:"pairing,omitempty"`
	Reason    string       `json:"reason,omitempty"`
	Inactive  bool         `json:"inactive,omitempty"`
	Serial    string       `json:"serial,omitempty"`
	Observed  float64      `json:"observed_at,omitempty"`
	Battery   *int         `json:"battery_percent,omitempty"`
	Frame     string       `json:"frame,omitempty"`
	Digest    string       `json:"room_sha256,omitempty"`
	Timing    string       `json:"timing,omitempty"`
	Points    []byte       `json:"points,omitempty"`
	Odometry  *roomGo2Pose `json:"odometry,omitempty"`
}

type roomGo2Position struct {
	Model3D                 *robotModel  `json:"model3d,omitempty"`
	JointPose               *jointPose   `json:"jointPose,omitempty"`
	Status                  string       `json:"status"`
	Source                  string       `json:"source,omitempty"`
	Pairing                 string       `json:"pairing,omitempty"`
	Reason                  string       `json:"reason,omitempty"`
	Serial                  string       `json:"serial,omitempty"`
	Frame                   string       `json:"frame,omitempty"`
	Digest                  string       `json:"room_sha256,omitempty"`
	Observed                float64      `json:"observed_at,omitempty"`
	Expires                 float64      `json:"expires_at,omitempty"`
	Method                  string       `json:"method,omitempty"`
	TrackingState           string       `json:"tracking_state,omitempty"`
	Lidar                   bool         `json:"lidar,omitempty"`
	Odometry                bool         `json:"odometry,omitempty"`
	Pose                    *roomGo2Pose `json:"pose,omitempty"`
	NavigationBlockedReason string       `json:"navigation_blocked_reason,omitempty"`
}

func (s *Server) addRoomGo2Readings(protocol *mcpserver.MCPServer) {
	schema := func(value any) json.RawMessage {
		raw, err := json.Marshal(actionSchema(value))
		if err != nil {
			panic("invalid static Go2 reading schema: " + err.Error())
		}
		return raw
	}
	for _, spec := range []struct {
		name, description string
		input, output     any
		limit             int
	}{
		{"room_go2_pairings", "List paired Go2 robots and their link status without discovery.", struct{}{}, roomGo2Pairs{}, maxTwinResult},
		{"room_go2_battery", "Read fresh battery charge from a running Go2 telemetry feed.", struct {
			Serial string `json:"serial"`
		}{}, roomGo2Observation{}, maxTwinResult},
		{"room_go2_pose", "Read a measured Go2 pose for one saved room scan without taking control.", roomGo2Target{}, roomGo2Position{}, maxTwinResult},
		{"room_go2_scan", "Read a bounded point sample from an active Go2 feed for display matching only.", roomGo2Target{}, roomGo2Observation{}, 410000},
	} {
		tool := mcp.NewTool(spec.name, mcp.WithDescription(spec.description), mcp.WithRawInputSchema(schema(spec.input)), mcp.WithRawOutputSchema(schema(spec.output)),
			mcp.WithReadOnlyHintAnnotation(true), mcp.WithDestructiveHintAnnotation(false), mcp.WithIdempotentHintAnnotation(true), mcp.WithOpenWorldHintAnnotation(false))
		protocol.AddTool(tool, func(ctx context.Context, call mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			target, ok := roomGo2Arguments(spec.name, call.Params.RawArguments)
			if !ok {
				return mcp.NewToolResultError("Invalid Go2 observation arguments."), nil
			}
			ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
			defer cancel()
			value, err := s.observeRoomGo2(ctx, spec.name, target)
			if err != nil || ctx.Err() != nil {
				return mcp.NewToolResultError("Go2 observations unavailable."), nil
			}
			out := &mcp.CallToolResult{StructuredContent: value, Content: []mcp.Content{}}
			if raw, err := json.Marshal(out); err != nil || len(raw) > spec.limit {
				return mcp.NewToolResultError("Invalid or oversized Go2 observation."), nil
			}
			return out, nil
		})
	}
}

func roomGo2Arguments(tool string, raw json.RawMessage) (roomGo2Target, bool) {
	var t roomGo2Target
	if tool == "room_go2_pairings" {
		return t, len(raw) == 0 || gestureInput(raw, &t)
	}
	if tool == "room_go2_battery" {
		ok := gestureInput(raw, &t, "serial") && unitree.ValidSerial(t.Serial)
		return t, ok
	}
	if (tool != "room_go2_pose" && tool != "room_go2_scan") ||
		!gestureInput(raw, &t, "serial", "room_id", "model_revision", "room_sha256") || !unitree.ValidSerial(t.Serial) {
		return t, false
	}
	t.Room, t.Digest = strings.ToLower(t.Room), strings.ToLower(t.Digest)
	_, err := hex.DecodeString(t.Digest)
	return t, validID(t.Room) && len(t.Digest) == 64 && err == nil &&
		len(t.Revision) > 0 && len(t.Revision) <= 128 && strings.TrimSpace(t.Revision) == t.Revision &&
		!strings.Contains(t.Revision, "/") && !strings.ContainsFunc(t.Revision, unicode.IsControl)
}

func roomGo2Label(value string, limit int) string {
	if len(value) > limit || !utf8.ValidString(value) || strings.ContainsFunc(value, func(r rune) bool { return !unicode.IsPrint(r) || r == '<' || r == '>' || r == unicode.ReplacementChar }) {
		return ""
	}
	value = strings.TrimSpace(value)
	if _, err := hex.DecodeString(value); len(value) == 32 && err == nil {
		return ""
	}
	return value
}

func (s *Server) roomGo2Pairs(ctx context.Context, serial string) (roomGo2Pairs, string, error) {
	var rows roomGo2Pairs
	if s.Conn == nil {
		return rows, "", errors.New("no gateway")
	}
	list, err := pb.NewWendyUnitreeServiceClient(s.Conn).ListUnitreePairings(ctx, &pb.ListUnitreePairingsRequest{})
	if err != nil {
		return rows, "", err
	}
	rows.Robots = []roomGo2Pair{}
	seen := map[string]bool{}
	pairing := "removed"
	connected := 0
	for _, robot := range list.GetRobots() {
		if !robot.GetPaired() {
			continue
		}
		id := robot.GetSerial()
		if seen[id] || !unitree.ValidSerial(id) || len(rows.Robots) >= 64 {
			return rows, "", errors.New("ambiguous pairing")
		}
		seen[id] = true
		if robot.GetConnected() {
			connected++
		}
		if id == serial {
			pairing = "offline"
			if robot.GetConnected() {
				pairing = ""
			}
		}
		rows.Robots = append(rows.Robots, roomGo2Pair{Serial: id, Name: roomGo2Label(robot.GetName(), 96), Connected: robot.GetConnected()})
	}
	if serial != "" && pairing == "" && connected != 1 {
		return rows, "", errors.New("ambiguous connection")
	}
	return rows, pairing, nil
}

func (s *Server) observeRoomGo2(ctx context.Context, tool string, t roomGo2Target) (any, error) {
	pairs, pairing, err := s.roomGo2Pairs(ctx, t.Serial)
	if err != nil || tool == "room_go2_pairings" {
		return pairs, err
	}
	unavailable := func(pairing string) any {
		return roomGo2Observation{Status: "unavailable", Pairing: pairing}
	}
	changed := func() bool {
		return t.Room != "" && (s.Store == nil || s.Store.matchesPoseRoom(t.Room, t.frame(), t.Digest) != nil)
	}
	if pairing != "" || changed() {
		return unavailable(pairing), nil
	}
	var value any
	if tool == "room_go2_pose" {
		value = s.roomGo2Position(t)
	} else {
		wait := 4 * time.Second
		frame := t.frame()
		if tool == "room_go2_battery" {
			frame = ""
			wait = 3 * time.Second
		}
		read, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		value = s.roomReads.read(read, t.Serial, frame, t.Digest)
	}
	_, pairing, err = s.roomGo2Pairs(ctx, t.Serial)
	if err != nil || pairing != "" || changed() {
		return unavailable(pairing), err
	}
	return value, nil
}

func validDisplayPose(p *roomGo2Pose) bool {
	return p != nil && math.Hypot(p.X, p.Y) <= 1500 && math.Abs(p.Heading) <= math.Pi
}

// An already aligned controller can report timestamped odometry in the room
// while the LiDAR clock is rounded. Require the complete arrival proof and
// its shorter lifetime. No raw scan, display estimate or unconfirmed choice
// qualifies. This is read-only and never grants control or changes a pose.
func (out *roomGo2Reading) observedPose(s twinrobot.SiteRobotSnapshot, frame, digest string, now time.Time) {
	if !s.UsingArrivalTiming && !s.TimingUnavailable {
		out.mapPose(s, frame, digest, now)
		return
	}
	if !s.Pose || !s.ScanReady || !s.MeasurementsReady || s.StopUnconfirmed || !s.SupervisedArrival || !s.SupervisedArrivalReady ||
		!s.UsingArrivalTiming || !s.TimingUnavailable {
		return
	}
	at := time.Unix(0, s.PoseCapturedUnixNanos)
	if at.After(now) || now.Sub(at) >= sitenav.SupervisedArrivalMaxAge {
		return
	}
	out.Expires = min(out.Expires, roomClock(at.Add(sitenav.SupervisedArrivalMaxAge)))
	out.alignedPose(s, frame, digest, now, "assisted_lidar_odometry", sitenav.SupervisedArrivalMaxAge)
}

func measuredGo2Reading(serial, frame, digest string, reading twinrobot.SensorReading, now time.Time) roomGo2Reading {
	out := roomGo2Reading{Serial: serial, Source: "physical", Frame: frame, Digest: digest, Lidar: reading.Lidar, Odometry: reading.Odometry}
	state := reading.Snapshot
	at := time.Unix(0, state.PoseCapturedUnixNanos)
	if !state.Pose || !sitenav.Fresh(at, now) || at.After(now) {
		return out
	}
	out.Observed = roomClock(at)
	out.Expires = roomClock(at.Add(sitenav.MaxAge))
	out.observedPose(state, frame, digest, now)
	return out
}

func (r *roomGo2Observations) measured(serial, frame, digest string, reading twinrobot.SensorReading) {
	position := measuredGo2Reading(serial, frame, digest, reading, time.Now())
	r.mu.Lock()
	r.position = position
	r.mu.Unlock()
}

func (s *Server) roomGo2Position(t roomGo2Target) roomGo2Position {
	out := roomGo2Position{Serial: t.Serial, Frame: t.frame(), Digest: t.Digest, Source: "physical", Status: "observing"}
	s.mu.Lock()
	observer := s.observers[t.Serial]
	s.mu.Unlock()
	s.roomFeedMu.Lock()
	feed := s.roomFeeds[t.Room]
	s.roomFeedMu.Unlock()
	s.roomReads.mu.Lock()
	current := s.roomReads.position
	s.roomReads.mu.Unlock()
	var state twinrobot.SiteRobotSnapshot
	if observer != nil && observer.serial == t.Serial {
		state = observer.robot.Status()
		if state.Disconnected {
			// The agent checks the pairing on both sides of this read. A
			// retired controller must not mask independent room telemetry or
			// lend its old registration to the next position.
			if state.Moving || state.StopUnconfirmed {
				out.Status = "unavailable"
				return out
			}
			feed = nil
		} else {
			if state.Frame != "" && !strings.EqualFold(state.Frame, t.frame()) {
				return out
			}
			measured := measuredGo2Reading(t.Serial, t.frame(), t.Digest, twinrobot.SensorReading{Snapshot: state, Lidar: state.ScanReady, Odometry: state.Pose}, time.Now())
			if measured.Pose != nil {
				current = measured
			}
		}
	}
	if feed != nil && feed.track.serial == t.Serial && strings.EqualFold(feed.frame, t.frame()) && feed.digest == t.Digest {
		sample := feed.passivePosition(time.Now(), state.Moving)
		if sample.Pose == nil && feed.ctx.Err() == nil && feed.track.ctx.Err() == nil {
			feed.mu.Lock()
			if feed.latest.Status == "observing" {
				sample = feed.latest
			}
			feed.mu.Unlock()
		}
		if sample.Observed > current.Observed || current.Pose == nil {
			current = sample
		}
	}
	now := roomClock(time.Now())
	if current.Serial != t.Serial || current.Source != "physical" || current.Paired != nil && !*current.Paired ||
		!strings.EqualFold(current.Frame, t.frame()) || current.Digest != t.Digest ||
		!(current.Observed > 0 && current.Observed <= now+.05 && current.Expires > now && current.Expires > current.Observed && current.Expires <= current.Observed+4) {
		return out
	}
	if current.NavigationBlockedReason != "" {
		out.NavigationBlockedReason = roomGo2Label(current.NavigationBlockedReason, 240)
		if out.NavigationBlockedReason == "" {
			out.NavigationBlockedReason = "Waiting for navigation data."
		}
		out.Observed, out.Expires = current.Observed, current.Expires
	}
	registered := current.Method == "operator_odometry" || current.Method == "assisted_lidar_odometry"
	measured := current.Method == "lidar_odometry" && current.Lidar && current.Odometry
	if current.Status != "located" || current.TrackingState == "reacquiring" || !validDisplayPose(current.Pose) || !registered && !measured {
		return out
	}
	out.Status, out.Pose, out.Method = "located", current.Pose, current.Method
	out.Model3D = &go2Model
	out.JointPose = s.roomReads.readJoints(t.Serial, t.frame(), t.Digest, state)
	out.Observed, out.Expires = current.Observed, current.Expires
	out.TrackingState, out.Lidar, out.Odometry = current.TrackingState, current.Lidar, current.Odometry
	return out
}
