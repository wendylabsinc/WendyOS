package twin

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

const roomControlIdle = 15 * time.Second
const go2NavigationTimingBlocked = "This controller cannot verify Go2 LiDAR timing."

type roomControlOwner struct {
	handle              string
	ctx                 context.Context
	sealed, matching    bool
	lastMatch           time.Time
	matchMessage        string
	room, frame, digest string
	sequence            uint64
	token               string
	tokenAt             time.Time
	tokenArrival        bool
	goal                *roomControlGoal
	plan                *twinrobot.RoomPlan
	previewID           string
	choices             map[string]twinrobot.RoomPositionReview
	offered             bool
	confirming          bool
	generation          uint64
	guard               func() error
	cancel              context.CancelFunc
	idle                *time.Timer
}
type roomControlRequest struct {
	Action          string                `json:"action"`
	Serial          string                `json:"serial"`
	Frame           string                `json:"frame"`
	Digest          string                `json:"room_sha256"`
	Handle          string                `json:"handle"`
	Sequence        uint64                `json:"sequence"`
	Token           string                `json:"control_token"`
	ConfirmPosition string                `json:"confirm_position,omitempty"`
	PreviewPosition string                `json:"preview_position,omitempty"`
	Waypoints       []roomControlWaypoint `json:"waypoints,omitempty"`
	X               *float64              `json:"x_m"`
	Y               *float64              `json:"y_m"`
	Floor           *float64              `json:"floor_m"`
}
type roomRoutePoint struct {
	X float64 `json:"x_m"`
	Y float64 `json:"y_m"`
}
type roomControlReply struct {
	RetryAfterMS int                    `json:"retry_after_ms,omitempty"`
	Preview     bool                  `json:"route_preview,omitempty"`
	Positions   []roomControlPosition `json:"positions,omitempty"`
	Supervised  bool                  `json:"supervised,omitempty"`
	MaxDistance float64               `json:"max_distance_m,omitempty"`
	Status      string                `json:"status"`
	Terminal    bool                  `json:"terminal,omitempty"`
	Handle      string                `json:"handle,omitempty"`
	Token       string                `json:"control_token,omitempty"`
	Reason      string                `json:"reason,omitempty"`
	Pose        *roomGo2Pose          `json:"pose,omitempty"`
	Route       []roomRoutePoint      `json:"route,omitempty"`
	Stops       []roomRoutePoint      `json:"stops,omitempty"`
	Completed   int                   `json:"completed_stops,omitempty"`
}

func roomControlBlocked(reason string) roomControlReply {
	return roomControlReply{Status: "blocked", Reason: reason}
}

// A terminal block requires releasing this selection, not another poll.
func roomControlTerminal(reason string) roomControlReply {
	return roomControlReply{Status: "blocked", Terminal: true, Reason: reason}
}

func (s *Server) newRoomControl(id, handle string, session *robotSession, q roomControlRequest) *roomControlOwner {
	ctx, cancel := context.WithCancel(s.Context)
	c := &roomControlOwner{ctx: ctx, handle: handle, room: id, frame: q.Frame, digest: q.Digest, guard: s.motionGuard(ctx, q.Serial), cancel: cancel}
	c.idle = time.AfterFunc(roomControlIdle, func() { s.expireRoomControl(session, c) })
	return c
}

func (s *Server) expireRoomControl(session *robotSession, c *roomControlOwner) {
	// Revoke motion immediately. A replacement can reuse this observer with a
	// new handle, so check both identities under the same locks as release.
	c.cancel()
	session.operatorMu.RLock()
	defer session.operatorMu.RUnlock()
	s.mu.Lock()
	current := s.robots[c.handle] == session && session.roomControl == c
	s.mu.Unlock()
	if !current {
		return
	}
	// A chat command can use this observer without a room handle. Never send
	// a delayed release Stop over a newer job, including between its steps.
	_, done := s.beginCommandSetup(s.Context, session.serial, true)
	if done != nil {
		defer done()
	}
	idle := done != nil && session.jobsIdle()
	s.mu.Lock()
	if s.robots[c.handle] != session || session.roomControl != c {
		s.mu.Unlock()
		return
	}
	if !idle {
		if s.Context.Err() == nil {
			c.idle.Reset(time.Second)
		}
		s.mu.Unlock()
		return
	}
	s.releaseRoomControlLocked(session, c)
}

// Called with the operator read lock and s.mu held. Drop s.mu before Stop,
// keeping the operator lock until the controller has fenced all old orders.
func (s *Server) releaseRoomControlLocked(session *robotSession, c *roomControlOwner) roomControlReply {
	delete(s.robots, c.handle)
	c.sealed, c.token = true, ""
	c.cancel()
	c.idle.Stop()
	s.mu.Unlock()
	session.robot.ReleaseOperator()
	if v := session.robot.Status(); v.StopUnconfirmed {
		return roomControlTerminal(v.Message)
	}
	return roomControlReply{Status: "released"}
}

func (s *Server) motionGuard(ctx context.Context, serial string) func() error {
	t := &bridgeTemperatures{singleBody: serial != "" && os.Getenv("BRIDGE_GO2_SINGLE_BODY_SERIAL") == serial}
	g := &bridgeOrinThermal{}
	go t.monitor(ctx, s.Conn, serial, s.capture)
	if t.singleBody {
		go g.monitor(ctx, s.Conn)
	}
	return func() error {
		if ctx.Err() != nil {
			return errors.New("Controller session expired.")
		}
		now := time.Now()
		if t.singleBody {
			g.request(now)
		}
		if err := t.check(now); err != nil {
			return err
		}
		if t.singleBody {
			return g.check(now)
		}
		return computeThermal("/sys/class/thermal")
	}
}

func (s *Server) roomControlPaired(ctx context.Context, serial string) bool {
	if serial == "" || s.Conn == nil {
		return false
	}
	list, err := pb.NewWendyUnitreeServiceClient(s.Conn).ListUnitreePairings(ctx, &pb.ListUnitreePairingsRequest{})
	if err != nil {
		return false
	}
	for _, r := range list.GetRobots() {
		if r.GetSerial() == serial && r.GetPaired() && r.GetConnected() {
			return true
		}
	}
	return false
}

func (s *Server) selectRoomControl(ctx context.Context, id string, q roomControlRequest) roomControlReply {
	if q.Serial == "" || q.Handle != "" || s.Store.matchesPoseRoom(id, q.Frame, q.Digest) != nil {
		return roomControlBlocked("Select the paired Go2 in the current room revision.")
	}
	var goal *roomControlGoal
	if q.X != nil || q.Y != nil || q.Floor != nil || q.Waypoints != nil {
		var err error
		if goal, err = s.floorGoal(q); err != nil {
			return roomControlTerminal(err.Error())
		}
	}
	if !s.roomControlPaired(ctx, q.Serial) {
		return roomControlBlocked("The selected Go2 is not connected to this gateway.")
	}
	// An observed hardware limitation can be reported on selection without
	// acquiring a controller. The controller still checks its own sensors.
	s.roomFeedMu.Lock()
	feed := s.roomFeeds[strings.ToLower(id)]
	s.roomFeedMu.Unlock()
	if feed != nil && feed.track.serial == q.Serial && strings.EqualFold(feed.frame, q.Frame) && feed.digest == q.Digest {
		select {
		case <-feed.ready:
			if reason := feed.read(ctx).NavigationBlockedReason; reason != "" {
				return roomControlTerminal(reason)
			}
		default:
		}
	}
	handle, err := s.openRobot(twinrobot.Request{Serial: q.Serial, Frame: q.Frame}, true, true)
	if errors.Is(err, ErrRobotBusy) {
		return roomControlReply{Status: "blocked", RetryAfterMS: 2000, Reason: "The Go2 controller is in use."}
	}
	if err != nil {
		return roomControlBlocked(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	owner := s.robots[handle]
	if owner == nil || owner.serial != q.Serial {
		return roomControlTerminal("Controller session expired.")
	}
	if owner.roomControl != nil {
		owner.roomControl.cancel()
		owner.roomControl.idle.Stop()
	}
	owner.roomControl = s.newRoomControl(id, handle, owner, q)
	owner.roomControl.goal = goal
	return roomControlReply{Status: "selected", Handle: handle, Preview: goal != nil}
}

func roomControllerState(v twinrobot.SiteRobotSnapshot, frame string) roomControlReply {
	if v.Disconnected {
		return roomControlTerminal("Go2 disconnected from its controller.")
	}
	if v.StopUnconfirmed {
		return roomControlTerminal(v.Message)
	}
	if v.UsingArrivalTiming || v.TimingUnavailable {
		if !v.SupervisedArrival {
			return roomControlTerminal(go2NavigationTimingBlocked)
		}
		if !v.SupervisedArrivalReady || !v.UsingArrivalTiming || !v.TimingUnavailable {
			if v.Moving {
				return roomControlTerminal("Go2 scan timing was lost. Check the robot.")
			}
			if v.ReadinessMessage != "" && !v.MeasurementsReady {
				return roomControlBlocked(v.ReadinessMessage)
			}
			if v.SupervisedArrivalWait != "" {
				return roomControlBlocked(v.SupervisedArrivalWait)
			}
			return roomControlBlocked("Waiting for new LiDAR scans and odometry.")
		}
	}
	if !v.Aligned {
		return roomControlBlocked("Waiting for a stationary room match from the Go2 controller.")
	}
	if !strings.EqualFold(v.Frame, frame) {
		return roomControlTerminal("Go2's tracked room changed. Reconnect to open its current room.")
	}
	if !v.Pose || !v.Ready || !v.MeasurementsReady {
		msg := v.ReadinessMessage
		if msg == "" || (!v.Ready && v.MeasurementsReady) {
			msg = v.Message
		}

		if msg == "" {
			msg = "Waiting for current Go2 pose, LiDAR and floor clearance."
		}
		return roomControlBlocked(msg)
	}
	out := roomControlReply{Status: "ready", Supervised: v.UsingArrivalTiming, Pose: &roomGo2Pose{v.X, -v.Z, math.Remainder(v.Yaw, 2*math.Pi)}}
	if out.Supervised {
		out.MaxDistance = twinrobot.MaxSupervisedLegMeters
	}
	if v.Moving {
		out.Status = "moving"
	}
	for _, p := range v.Route {
		out.Route = append(out.Route, roomRoutePoint{p.X, p.Y})
	}
	return out
}

func (s *Server) roomGo2Control(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var q roomControlRequest
	if !decode(w, r, &q, 4096) {
		return
	}
	id := r.PathValue("id")
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	var out roomControlReply
	switch q.Action {
	case "select":
		out = s.selectRoomControl(ctx, id, q)
	case "poll", "move", "stop", "release":
		out = s.useRoomControl(ctx, id, q)
	default:
		out = roomControlBlocked("Unknown Go2 control action.")
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) useRoomControl(ctx context.Context, id string, q roomControlRequest) roomControlReply {
	s.mu.Lock()
	session := s.robots[q.Handle]
	s.mu.Unlock()
	if session == nil {
		return roomControlTerminal("Controller session expired. Select Go2 again.")
	}
	session.operatorMu.RLock()
	defer session.operatorMu.RUnlock()
	s.mu.Lock()
	c := session.roomControl
	if s.robots[q.Handle] != session || c == nil || c.handle != q.Handle || c.room != id {
		s.mu.Unlock()
		return roomControlTerminal("Controller session expired. Select Go2 again.")
	}
	if q.Action == "release" {
		return s.releaseRoomControlLocked(session, c)
	}
	now := time.Now()
	if q.Action == "stop" {
		// Leave expiry armed in case the browser never sends release.
		c.sealed = true
		c.cancel()
		// Stop remains valid when the room, selection or prior click token is stale.
		// Locally generated Stop uses the next native order even for an old browser packet.
		next := max(c.sequence+1, q.Sequence)
		if next >= (^uint64(0)-session.sequenceBase)/desktopSequenceStride {
			next = c.sequence + 1
		}
		if next >= (^uint64(0)-session.sequenceBase)/desktopSequenceStride {
			return s.releaseRoomControlLocked(session, c)
		}
		c.sequence, c.token = next, ""
		sequence := session.sequenceBase + next*desktopSequenceStride
		session.lastReserved = max(session.lastReserved, sequence+desktopSequenceStride-1)
		s.mu.Unlock()
		session.robot.Stop(sequence)
		if v := session.robot.Status(); v.StopUnconfirmed {
			return roomControlTerminal(v.Message)
		}
		return roomControlReply{Status: "stopped", Handle: q.Handle}
	}
	if c.sealed || c.ctx.Err() != nil || time.Since(session.lastActivity) >= roomControlIdle || session.serial != q.Serial || !strings.EqualFold(c.frame, q.Frame) || c.digest != q.Digest {
		s.mu.Unlock()
		return roomControlTerminal("Selection changed or expired.")
	}
	seq := uint64(0)
	var review twinrobot.RoomPositionReview
	var plan *twinrobot.RoomPlan
	clickAt, clickArrival, generation := c.tokenAt, c.tokenArrival, c.generation
	if q.Action == "move" {
		if c.goal != nil && (c.sequence != 0 || c.plan == nil) || c.goal == nil && q.Waypoints != nil {
			s.mu.Unlock()
			return roomControlBlocked("Check the selected route again.")
		}
		if q.Sequence <= c.sequence || q.Sequence >= (^uint64(0)-session.sequenceBase)/desktopSequenceStride ||
			c.token == "" || c.token != q.Token || now.Sub(c.tokenAt) >= 3*time.Second {
			s.mu.Unlock()
			return roomControlBlocked("Floor click expired or superseded.")
		}
		if c.offered {
			review = c.choices[q.ConfirmPosition]
		}
		if c.offered && review == nil || !c.offered && q.ConfirmPosition != "" || c.goal != nil && c.previewID != q.ConfirmPosition {
			s.mu.Unlock()
			return roomControlBlocked("Check the Go2 position and heading again.")
		}
		plan, c.plan = c.plan, nil
		c.sequence, c.token, c.offered, c.choices = q.Sequence, "", false, nil
		// Invalidate older polls before leaving the lock for pairing,
		// fit verification and route checks. Polls still renew the native
		// supervisor heartbeat while the move request is being checked.
		c.generation++
		generation = c.generation
		c.confirming = true
		defer func() {
			s.mu.Lock()
			c.confirming = false
			s.mu.Unlock()
		}()
		seq = session.sequenceBase + q.Sequence*desktopSequenceStride
		session.lastReserved = max(session.lastReserved, seq+desktopSequenceStride-1)
	}
	s.mu.Unlock()
	// An interrupted readiness check retires any unused grant, including
	// clicks in flight while the gateway rechecks the room or pairing.
	revoke := func() {
		s.mu.Lock()
		if c.generation == generation {
			c.token, c.offered, c.choices = "", false, nil
			c.generation++
		}
		s.mu.Unlock()
	}
	if err := s.Store.matchesPoseRoom(id, q.Frame, q.Digest); err != nil {
		revoke()
		return roomControlTerminal("The selected room changed.")
	}
	s.mu.Lock()
	if s.robots[q.Handle] != session || c.sealed || c.ctx.Err() != nil || time.Since(session.lastActivity) >= roomControlIdle || !c.idle.Stop() {
		s.mu.Unlock()
		return roomControlTerminal("Controller session expired. Select Go2 again.")
	}
	c.idle.Reset(roomControlIdle)
	session.lastActivity = time.Now()
	confirming := c.confirming
	preview := c.goal != nil && c.sequence == 0
	tripStarted := c.goal != nil && c.sequence != 0
	s.mu.Unlock()
	if q.Action == "poll" {
		v := session.robot.Snapshot()
		if confirming {
			return roomControlReply{Status: "confirming", Handle: q.Handle}
		}
		out := roomControllerState(v, c.frame)
		if out.Status == "blocked" {
			if !v.Aligned && !v.Moving && !v.Disconnected && !v.StopUnconfirmed && v.Pose && v.IdleMeasurementsReady && v.ScanReady && !out.Terminal &&
				(!v.UsingArrivalTiming && !v.TimingUnavailable || v.SupervisedArrival && v.SupervisedArrivalReady && v.UsingArrivalTiming && v.TimingUnavailable) {
				if review, ok := s.roomControlReview(ctx, session, c, generation, v, q.PreviewPosition); ok {
					return review
				}
				revoke()
				out.Reason = s.matchRoomForControl(session, c)
			} else {
				revoke()
			}
			return out
		}
		if err := c.guard(); err != nil {
			revoke()
			return roomControlBlocked(err.Error())
		}
		if preview && !v.Moving {
			var err error
			plan, err = c.goal.preview(ctx, session.robot, c.frame, &out)
			if err != nil {
				revoke()
				return roomControlBlocked(err.Error())
			}
		}
		s.mu.Lock()
		if s.robots[q.Handle] != session || c.sealed || c.ctx.Err() != nil {
			s.mu.Unlock()
			return roomControlTerminal("Controller session expired.")
		}
		if c.confirming {
			s.mu.Unlock()
			return roomControlReply{Status: "confirming", Handle: q.Handle}
		}
		if c.generation != generation {
			s.mu.Unlock()
			return roomControlBlocked("Checking current Go2 readiness.")
		}
		if c.offered || c.tokenArrival != out.Supervised {
			c.offered, c.choices = false, nil
			c.previewID = ""
			c.generation++
			c.token = ""
			c.tokenArrival = out.Supervised
		}
		c.recordPlan(plan)
		if tripStarted {
			out.Completed = v.RoomStopsReached
		}
		if c.token == "" || time.Since(c.tokenAt) > 2*time.Second {
			c.token, c.tokenAt = uuid.NewString(), time.Now()
		}
		out.Token = c.token
		out.Handle = q.Handle
		s.mu.Unlock()
		return out
	}
	if !s.roomControlPaired(ctx, q.Serial) {
		return roomControlBlocked("The selected Go2 is no longer connected.")
	}
	goal, err := s.floorGoal(q)
	if err != nil {
		return roomControlBlocked(err.Error())
	}
	if c.goal != nil && !c.goal.matches(goal) {
		return roomControlBlocked("The destination changed. Pick it again.")
	}
	validClick := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.robots[q.Handle] == session && session.roomControl == c && !c.sealed && c.sequence == q.Sequence &&
			c.generation == generation && ctx.Err() == nil && c.ctx.Err() == nil && time.Since(clickAt) < 3*time.Second
	}
	if review != nil {
		if err = c.guard(); err != nil {
			return roomControlBlocked(err.Error())
		}
		v := session.robot.Status()
		if v.Aligned || v.Moving || v.Disconnected || v.StopUnconfirmed || v.OperatorLeaseExpired || !v.Pose || !v.ScanReady || !v.MeasurementsReady ||
			clickArrival != v.UsingArrivalTiming || clickArrival != v.TimingUnavailable || clickArrival && (!v.SupervisedArrival || !v.SupervisedArrivalReady) || !validClick() {
			return roomControlBlocked("The Go2 position needs a new check.")
		}
		if err = review.Confirm(c.ctx, c.frame); err != nil {
			return roomControlBlocked(err.Error())
		}
	}
	v := session.robot.Status()
	out := roomControllerState(v, c.frame)
	if out.Status == "blocked" {
		return out
	}
	if clickArrival != out.Supervised {
		return roomControlBlocked("Go2 scan timing changed. Check the route again.")
	}
	if v.OperatorLeaseExpired {
		return roomControlBlocked("Go2 controller heartbeat expired.")
	}
	if !validClick() {
		return roomControlBlocked("Floor click expired or superseded.")
	}
	if plan != nil {
		driver, ok := session.robot.(interface {
			GuardedRoomRoute(uint64, string, *twinrobot.RoomPlan, func() error) error
		})
		if !ok {
			return roomControlBlocked("Guarded Go2 route planning is unavailable on this controller.")
		}
		err = driver.GuardedRoomRoute(seq, c.frame, plan, c.guard)
	} else {
		driver, ok := session.robot.(interface {
			GuardedSurfaceDestination(uint64, string, float64, float64, float64, func() error) error
		})
		if !ok {
			return roomControlBlocked("Guarded Go2 navigation is unavailable on this controller.")
		}
		err = driver.GuardedSurfaceDestination(seq, c.frame, *q.X, -*q.Y, *q.Floor, c.guard)
	}
	if err != nil {
		return roomControlBlocked(err.Error())
	}
	return roomControllerState(session.robot.Status(), c.frame)
}

// The native room geometry is metric Y-up. Accept a hit on an architectural
// surface at the submitted elevation. The native route engine additionally
// checks that elevation against the robot's actual floor or measured ramp.
func roomFloorPoint(mesh []float64, x, y, height float64) bool {
	z := -y
	for i := 0; i+8 < len(mesh); i += 9 {
		ax, ay, az := mesh[i], mesh[i+1], mesh[i+2]
		bx, by, bz := mesh[i+3]-ax, mesh[i+4]-ay, mesh[i+5]-az
		cx, cy, cz := mesh[i+6]-ax, mesh[i+7]-ay, mesh[i+8]-az
		det := bx*cz - bz*cx
		if math.Abs(det) < 1e-8 {
			continue
		}
		u := ((x-ax)*cz - (z-az)*cx) / det
		v := (bx*(z-az) - bz*(x-ax)) / det
		if u >= -1e-6 && v >= -1e-6 && u+v <= 1.000001 && math.Abs(ay+u*by+v*cy-height) <= .04 {
			return true
		}
	}
	return false
}

// The same stationary scan matcher used by native commands can confirm its
// own unique fresh result. A display registration never enters this path.
func (s *Server) matchRoomForControl(session *robotSession, c *roomControlOwner) string {
	matcher, ok := session.robot.(interface {
		LocalizeForOperator(context.Context, twinrobot.SiteFusionRequest) (twinrobot.CommandResult, []twinrobot.RoomPositionReview)
	})
	if !ok {
		return "Waiting for the native controller to confirm the room pose."
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.sealed || c.ctx.Err() != nil || c.confirming {
		return "Controller session expired."
	}
	if !c.matching && time.Since(c.lastMatch) > 2*time.Second {
		c.matching = true
		c.lastMatch = time.Now()
		go func() {
			ctx, cancel := context.WithTimeout(c.ctx, 2*time.Second)
			defer cancel()
			reason := "Waiting for saved room geometry."
			var choices []twinrobot.RoomPositionReview
			room, err := s.Store.Frame(c.frame)
			if err == nil && room.LocalizationGeometry != nil && strings.EqualFold(room.LocalizationGeometry.Frame, c.frame) && ctx.Err() == nil {
				input := room.localizationMap(c.frame, session.serial)
				result, reviews := matcher.LocalizeForOperator(ctx, input)
				reason, choices = result.Message, reviews
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			c.matchMessage = reason
			c.matching = false
			if len(choices) > 0 && !c.sealed && ctx.Err() == nil && s.robots[c.handle] == session && session.roomControl == c {
				c.choices = make(map[string]twinrobot.RoomPositionReview, len(choices))
				for _, choice := range choices {
					c.choices[uuid.NewString()] = choice
				}
			}
		}()
	}
	if c.matchMessage != "" {
		return c.matchMessage
	}
	return "Matching the stationary Go2 LiDAR to this room."
}
