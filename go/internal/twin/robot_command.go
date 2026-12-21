package twin

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"strings"
	"time"
	"unicode"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

type robotCommander interface {
	ExecuteCommand(context.Context, twinrobot.Command) twinrobot.CommandResult
	CommandActive() bool
}

type robotCommandRequest struct {
	ManualSession      string   `json:"manual_session,omitempty"`
	Step               string   `json:"step,omitempty"`
	Confirmed          bool     `json:"confirmed,omitempty"`
	LocalizeOnFloorGap bool     `json:"localize_on_floor_gap,omitempty"`
	Query              string   `json:"query,omitempty"`
	Model              string   `json:"model,omitempty"`
	EvidenceID         string   `json:"evidence_id,omitempty"`
	Serial             string   `json:"serial"`
	Action             string   `json:"action"`
	RequestID          string   `json:"request_id,omitempty"`
	Destination        string   `json:"destination,omitempty"`
	RoomFrame          string   `json:"room_frame,omitempty"`
	XMeters            *float64 `json:"x_m,omitempty"`
	ZMeters            *float64 `json:"z_m,omitempty"`
	Degrees            int      `json:"degrees,omitempty"`
	DistanceMeters     float64  `json:"distance_meters,omitempty"`
}

// Coordinates are optional so zero is distinct from a missing axis. Receipts
// compare their values across decoding and persisted history.
func (q robotCommandRequest) sameCommand(other robotCommandRequest) bool {
	return reflect.DeepEqual(q, other)
}

// The chat transport reaches this through the selected agent's authenticated
// container stream. It shares the map's existing observer and controller.
type commandRobotOpener func(context.Context, string) (robotControl, error)

func (s *Server) robotCommand(w http.ResponseWriter, r *http.Request) {
	s.robotCommandUsing(w, r, s.openCommandRobot)
}

func (s *Server) robotCommandUsing(w http.ResponseWriter, r *http.Request, open commandRobotOpener) {
	s.robotCommandUsingSearch(w, r, open, beginPositionSearchOwner, beginLocalizationSearchOwner)
}

func (s *Server) robotCommandUsingSearch(w http.ResponseWriter, r *http.Request, open commandRobotOpener, beginPosition, beginSurvey activeSearchOwnerFactory) {
	var q robotCommandRequest
	if !decode(w, r, &q, 4096) {
		return
	}
	// Older gateways ignore this URL option and still handle the manual step.
	if r.URL.Query().Get("on_floor_gap") == "localize_active" {
		q.LocalizeOnFloorGap = true
	}
	if err := validateRobotCommand(q); err != nil {
		respond(w, nil, err)
		return
	}
	if q.Action == "recall_survey" {
		if s.Store == nil {
			respond(w, nil, errors.New("saved room store unavailable"))
			return
		}
		result, err := s.Store.recallSurvey(q.Query, q.Destination)
		respond(w, result, err)
		return
	}
	if q.Action == "recall_object" {
		result, err := s.Store.recallObject(q.Serial, q.Query, q.Destination)
		respond(w, result, err)
		return
	}
	var manual *manualObserver
	var completedStep bool
	if q.Action == "stop" {
		manual = s.cancelCommandSetups(q.Serial)
		if manual != nil {
			defer s.endManualStop(manual)
		}
	} else if q.Action != "status" && q.Action != "receipt" {
		// Stop cancels any in-flight setup. Never queue another motion behind
		// a gesture or a supervised keyboard order.
		setupContext, done := s.beginCommandSetup(r.Context(), q.Serial, q.manualAction())
		if done == nil {
			respond(w, nil, ErrRobotBusy)
			return
		}
		defer done()
		r = r.WithContext(setupContext)
	}
	switch q.Action {
	case "observe_manual":
		reply, err := s.observeManual(r.Context(), q.Serial)
		respond(w, reply, err)
		return
	case "release_manual":
		err := s.releaseManual(q.Serial, q.ManualSession)
		respond(w, twinrobot.CommandResult{State: "completed", Message: "Manual observations released."}, err)
		return
	case "manual_step":
		var err error
		manual, err = s.beginManualStep(q)
		if err != nil {
			respond(w, nil, err)
			return
		}
		defer func() { s.endManualStep(manual, completedStep) }()
		// The receipt stores the step and its identity, never the live handle.
		q.ManualSession = ""
	}
	if q.Action == "connect" {
		session, created, err := s.ensureCommandRobotRecovery(r.Context(), q.Serial, open, true)
		if err != nil {
			respond(w, nil, err)
			return
		}
		message := "Robot observation session already exists."
		if created {
			message = "Observations started. Check robot_status for current measurements before movement."
		}
		respond(w, twinrobot.CommandResult{State: "completed", Message: message, Snapshot: session.robot.Status()}, nil)
		return
	}
	autoEligible := q.Action == "map_room" || q.Action == "turn" || twinrobot.IsWalkAction(q.Action) || q.Action == "go_to" || q.Action == "localize" || q.Action == "localize_active" || isObjectSearchAction(q.Action)
	s.mu.Lock()
	session := s.observers[q.Serial]
	if q.Action == "status" || q.Action == "receipt" {
		manual = s.manual[q.Serial]
	}
	if manual != nil {
		session = manual.session
	}
	s.mu.Unlock()
	// Check history before opening a controller. Looking up a lost response
	// must work even while its robot is offline.
	if q.Action != "stop" && q.Action != "status" {
		old, err := s.commandHistory(session, q)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if old != nil {
			replyWithReceipt(w, q, old)
			return
		}
		if q.Action == "receipt" {
			respond(w, twinrobot.CommandResult{State: "unknown", Message: "No command receipt exists for this request; the prior outcome is unknown."}, nil)
			return
		}
	}
	autoSetup := manual == nil && autoEligible && (session == nil || session.robot.Status().Disconnected)
	if autoSetup {
		var err error
		session, _, err = s.ensureCommandRobot(r.Context(), q.Serial, open)
		if err != nil {
			respond(w, nil, err)
			return
		}
	}
	if session == nil {
		message := "No robot observations are active. To inspect this robot, call robot_command with action connect. For a localization request, call the localization action directly."
		if q.Action == "go_to_object" {
			message = "Object evidence is missing; find the object again before approaching."
		}
		if q.Action == "stop" {
			message = "Pending command startup canceled. No observation session exists to confirm a robot stop."
		}
		respond(w, nil, errors.New(message))
		return
	}
	state := session.robot.Status()
	if q.Action == "status" {
		if manual != nil {
			state = manual.readiness(state)
		}
		if q.Query != "" {
			out, err := s.surveyStatus(session, state, q.Query)
			respond(w, out, err)
			return
		}
		out := robotSearchStatus(session)
		places := map[string]RoomObject{}
		if state.Frame != "" {
			if room, err := s.Store.Frame(state.Frame); err == nil {
				places = room.Waypoints
				if recognized := room.recognizedDestinations(); len(recognized) > 0 {
					out["recognized_places"] = recognized
				}
			}
		}
		out["snapshot"], out["destinations"] = state, places
		respond(w, out, nil)
		return
	}
	controller, ok := session.robot.(robotCommander)
	if !ok {
		respond(w, nil, errors.New("robot controller does not support chat commands"))
		return
	}
	// Stop is always live, including when history is full. Repeating Stop never
	// starts movement, and must not return an old receipt while a new goal runs.
	if q.Action == "stop" {
		session.searchMu.Lock()
		if session.searchCancel != nil {
			session.searchCancel()
		}
		session.searchMu.Unlock()
		session.cancelFind()
		session.cancelActiveObject()
		respond(w, controller.ExecuteCommand(r.Context(), twinrobot.Command{Action: "stop"}), nil)
		return
	}
	// Receipts are retained for this observer's lifetime. Refuse new IDs once
	// full rather than evicting an old motion receipt and executing a late retry.
	session.commandMu.Lock()
	if old, exists := session.commandReceipts[q.RequestID]; exists {
		session.commandMu.Unlock()
		if !old.request.sameCommand(q) {
			respond(w, nil, actionFailure("request_id_conflict", "request_id was already used for a different command"))
			return
		}
		respond(w, old.result, nil)
		return
	}
	if session.commandRetired {
		session.commandMu.Unlock()
		respond(w, nil, errors.New("robot observations were replaced; retry with the same request_id on the current session"))
		return
	}
	if len(session.commandReceipts) >= 256 {
		session.commandMu.Unlock()
		respond(w, nil, errors.New("command history is full; reopen the robot view before sending another goal"))
		return
	}
	// Claim this ID durably before the action can affect the robot or room.
	existing, err := s.Store.savedCommand(q, true)
	if err != nil || existing != nil {
		session.commandMu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		} else {
			replyWithReceipt(w, q, existing)
		}
		return
	}
	if session.commandReceipts == nil {
		session.commandReceipts = map[string]robotCommandReceipt{}
	}
	session.commandReceipts[q.RequestID] = robotCommandReceipt{request: q, store: s.Store, result: twinrobot.CommandResult{State: "running", Message: "Command in progress."}}
	session.commandMu.Unlock()
	finish := func(result twinrobot.CommandResult) {
		respond(w, updateActiveReceipt(session, q, result), nil)
	}
	reject := func(message string) {
		finish(twinrobot.CommandResult{State: "rejected", Message: message, Snapshot: session.robot.Status()})
	}
	if q.Action == "manual_step" {
		// Do not queue a keypress until startup or a new connection is ready.
		current := manual.readiness(session.robot.Status())
		if !current.MeasurementsReady || current.Disconnected || current.Moving || !current.Pose || current.StopUnconfirmed {
			reject(current.ReadinessMessage)
			return
		}
		// During this exclusive setup only endManualStep can renew the
		// deadline. A delayed receipt reservation cannot extend the lease.
		if r.Context().Err() != nil || !time.Now().Before(manual.deadline) {
			reject("Manual step canceled or session expired.")
			return
		}
		result := controller.ExecuteCommand(r.Context(), q.manualOrder())
		completedStep = result.State == "completed"
		finish(result)
		return
	}
	idleLocalization := q.Action == "localize"
	waitForMeasurements := autoSetup
	if !state.Moving && !controller.CommandActive() {
		if idleLocalization {
			waitForMeasurements = waitForMeasurements || !state.IdleMeasurementsReady
		} else if autoEligible {
			waitForMeasurements = waitForMeasurements || !state.MeasurementsReady
		}
	}
	if waitForMeasurements {
		if err := waitCommandMeasurements(r.Context(), session.robot, idleLocalization); err != nil {
			outcome := "rejected"
			if r.Context().Err() != nil {
				outcome = "canceled"
			}
			finish(twinrobot.CommandResult{State: outcome, Message: err.Error(), Snapshot: session.robot.Status()})
			return
		}
		state = session.robot.Status()
	}
	if err := r.Context().Err(); err != nil {
		finish(twinrobot.CommandResult{State: "canceled", Message: err.Error(), Snapshot: session.robot.Status()})
		return
	}
	session.searchMu.Lock()
	searching := session.searchState == "searching"
	if q.Action == "stop" && session.searchCancel != nil {
		session.searchCancel()
	}
	session.searchMu.Unlock()
	session.findMu.Lock()
	finding := session.find.State == "searching"
	session.findMu.Unlock()
	if q.Action == "stop" {
		session.cancelFind()
	} else if searching || finding {
		reject("A search is active. Stop it before issuing another goal.")
		return
	}
	if q.Action == "localize" {
		finish(s.localizeCommand(r.Context(), session, q, controller))
		return
	}
	if q.Action == "map_room" {
		initial, launch := s.prepareRoomSurvey(r.Context(), session, q, beginSurvey)
		finish(initial)
		if launch != nil {
			launch()
		}
		return
	}
	if isObjectSearchAction(q.Action) {
		initial, launch := s.prepareActiveObjectSearch(r.Context(), session, q)
		finish(initial)
		if launch != nil {
			launch()
		}
		return
	}
	if q.Action == "localize_active" {
		initial, launch := s.prepareActiveLocalization(r.Context(), session, q, controller, beginPosition)
		finish(initial)
		if launch != nil {
			launch()
		}
		return
	}

	command := twinrobot.Command{Action: q.Action, Degrees: q.Degrees, DistanceMeters: q.DistanceMeters, LocalizeOnFloorGap: q.LocalizeOnFloorGap}
	if q.Action == "go_to_object" {
		var err error
		command, err = objectEvidenceCommand(session, q.EvidenceID)
		if err != nil {
			reject(err.Error())
			return
		}
	}
	if q.Action == "go_to" || q.Action == "remember" {
		if !state.Pose || !state.Aligned || state.Frame == "" || state.Moving {
			reject("Go2 needs a current map position and must be stationary.")
			return
		}
		room, err := s.Store.Frame(state.Frame)
		if err != nil {
			reject(err.Error())
			return
		}
		if q.RoomFrame != "" {
			if !strings.EqualFold(q.RoomFrame, state.Frame) {
				reject("The destination belongs to a different room or model revision.")
				return
			}
			command.Action, command.Frame = "navigate", state.Frame
			command.X, command.Z, command.MeasuredFloor = *q.XMeters, *q.ZMeters, true
			finish(controller.ExecuteCommand(r.Context(), command))
			return
		}
		name := strings.TrimSpace(q.Destination)
		label, target, err := room.namedWaypoint(name)
		if err != nil {
			reject(err.Error())
			return
		}
		if label != "" {
			name = label
		}
		if q.Action == "remember" {
			if controller.CommandActive() {
				reject("A robot command is active.")
				return
			}
			if err := s.Store.SaveWaypoint(state.Frame, name, RoomObject{X: state.X, Z: state.Z, SeenUnix: time.Now().Unix()}); err != nil {
				reject(err.Error())
				return
			}
			finish(twinrobot.CommandResult{State: "completed", Message: "Saved destination " + name + ".", Snapshot: state})
			return
		}
		if label == "" {
			target, err = room.recognizedDestination(name)
			if err != nil {
				reject(err.Error())
				return
			}
			command.MeasuredFloor = true
		}
		command.Action, command.Frame, command.X, command.Z = "navigate", state.Frame, target.X, target.Z
	}
	result := controller.ExecuteCommand(r.Context(), command)
	if q.LocalizeOnFloorGap && result.State == "rejected" && result.BeginFloorGapLocalization != nil {
		begin := func(ctx context.Context, _ robotControl) (activeSearchOwner, error) {
			return result.BeginFloorGapLocalization(ctx)
		}
		initial, launch := s.prepareActiveLocalization(r.Context(), session, q, controller, begin)
		initial.BlockedStep = result.Message
		finish(initial)
		if launch != nil {
			launch()
		}
		return
	}
	finish(result)
}

type robotCommandReceipt struct {
	store   *Store
	request robotCommandRequest
	result  twinrobot.CommandResult
}

// validateRobotCommand runs before opening subscriptions or preparing control.
// Controller checks remain authoritative for live geometry and readiness.
func validateRobotCommand(q robotCommandRequest) error {
	if q.manualAction() {
		return validateManualRequest(q)
	}
	if q.ManualSession != "" || q.Step != "" || q.Confirmed {
		return errors.New("manual session fields require an explicit manual action")
	}
	coordinates := q.RoomFrame != "" || q.XMeters != nil || q.ZMeters != nil
	if coordinates {
		id, revision, _ := strings.Cut(q.RoomFrame, "/")
		if q.Action != "go_to" || q.Destination != "" || !validID(id) || !validID(revision) ||
			q.XMeters == nil || q.ZMeters == nil || !(sitenav.Point{X: *q.XMeters, Y: *q.ZMeters}).Valid() {
			return errors.New("coordinate go_to requires room_frame (room UUID/model revision UUID) and finite x_m and z_m on the room floor, without a destination name")
		}
	}
	if q.LocalizeOnFloorGap && !twinrobot.IsWalkAction(q.Action) {
		return errors.New("floor-gap localization requires a manual walk")
	}
	if !unitree.ValidSerial(q.Serial) {
		return errors.New("invalid robot serial")
	}
	switch q.Action {
	case "recall_object", "recall_survey":
		if normalizeObject(q.Query, 160) == "" || len(q.Query) > 160 || strings.ContainsFunc(q.Query, unicode.IsControl) || len(q.Destination) > 80 || strings.ContainsFunc(q.Destination, unicode.IsControl) {
			return errors.New("provide an object description and an optional saved room name")
		}
		return nil
	case "status":
		if len(q.Query) > 160 || strings.ContainsFunc(q.Query, unicode.IsControl) {
			return errors.New("invalid survey query")
		}
		return nil
	case "connect":
		return nil
	case "map_room", "stop", "turn", "forward", "backward", "left", "right", "go_to", "remember", "go_to_object", "receipt", "localize", "localize_active", "find_active", "count_active":
	default:
		return errors.New("choose map_room, connect, status, stop, turn, forward, backward, left, right, go_to, go_to_object, remember, localize, localize_active, find_active, or count_active")
	}
	if len(q.RequestID) < 8 || len(q.RequestID) > 80 {
		return errors.New("request_id must contain 8 to 80 characters; reuse it for retries")
	}
	if isObjectSearchAction(q.Action) && (strings.TrimSpace(q.Query) == "" || len(q.Query) > 160 || strings.ContainsFunc(q.Query, unicode.IsControl) || len(q.Model) > 128 || strings.ContainsFunc(q.Model, unicode.IsControl)) {
		return errors.New("describe one object with 1 to 160 printable characters and an optional installed local model")
	}
	if q.Action == "turn" && (q.Degrees == 0 || q.Degrees < -180 || q.Degrees > 180) {
		return errors.New("turn by 1 to 180 degrees; positive is left, negative is right")
	}
	if twinrobot.IsWalkAction(q.Action) && (math.IsNaN(q.DistanceMeters) || math.IsInf(q.DistanceMeters, 0) || q.DistanceMeters < .1 || q.DistanceMeters > 2) {
		return fmt.Errorf("%s distance must be 0.1 to 2 meters", q.Action)
	}
	if (q.Action == "localize" || q.Action == "localize_active") && (len(strings.TrimSpace(q.Destination)) > 80 || strings.ContainsFunc(q.Destination, unicode.IsControl)) {
		return errors.New("room name must contain at most 80 printable characters")
	}
	if q.Action == "go_to" && !coordinates || q.Action == "remember" {
		name := strings.TrimSpace(q.Destination)
		if name == "" || len(name) > 80 || strings.ContainsFunc(name, unicode.IsControl) {
			return errors.New("name a destination using 1 to 80 printable characters")
		}
	}
	return nil
}

func (s *Server) openCommandRobot(ctx context.Context, serial string) (robotControl, error) {
	if s.Conn == nil {
		return nil, errors.New("robot gateway is unavailable")
	}
	robot, err := twinrobot.Open(ctx, s.Conn, serial, s.capture)
	if err != nil {
		// Normalize the concrete nil before converting to robotControl. A typed
		// nil interface otherwise looks non-nil to failed-open cleanup.
		return nil, err
	}
	return robot, nil
}

// Connecting starts observations and the same STOP/avoidance preparation used
// by the map. It never replaces another operator or invents a map alignment.
func (s *Server) ensureCommandRobot(ctx context.Context, serial string, open commandRobotOpener) (*robotSession, bool, error) {
	return s.ensureCommandRobotRecovery(ctx, serial, open, false)
}

func (s *Server) ensureCommandRobotRecovery(ctx context.Context, serial string, open commandRobotOpener, explicit bool) (*robotSession, bool, error) {
	s.openMu.Lock()
	defer s.openMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	s.mu.Lock()
	session := s.observers[serial]
	s.mu.Unlock()
	if session != nil && !session.robot.Status().Disconnected {
		return session, false, nil
	}
	if open == nil {
		return nil, false, errors.New("robot observation reconnect is unavailable")
	}
	previous := session
	var receipts map[string]robotCommandReceipt
	published := false
	if previous != nil {
		if err := retireDisconnectedCommands(previous, explicit); err != nil {
			return nil, false, err
		}
		defer func() {
			if !published {
				previous.commandMu.Lock()
				previous.commandRetired = false
				previous.commandMu.Unlock()
			}
		}()
		previous.commandMu.Lock()
		receipts = make(map[string]robotCommandReceipt, len(previous.commandReceipts))
		for id, receipt := range previous.commandReceipts {
			receipts[id] = receipt
		}
		previous.commandMu.Unlock()
		previous.pendingMu.Lock()
		if retire, ok := previous.robot.(interface{ Retire() }); ok {
			retire.Retire()
		} else {
			previous.robot.Close()
		}
		previous.pendingMu.Unlock()
	}
	if s.Context == nil || s.Context.Err() != nil {
		return nil, false, errors.New("robot gateway is unavailable")
	}
	// The observer outlives this HTTP request after successful setup. While
	// opening, request cancellation (including Stop) also cancels its transport.
	life, cancel := context.WithCancel(s.Context)
	stopCancel := context.AfterFunc(ctx, cancel)
	robot, err := open(life, serial)
	stopped := stopCancel()
	if err != nil || !stopped || ctx.Err() != nil {
		cancel()
		if robot != nil {
			robot.Close()
		}
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		if err == nil {
			err = context.Canceled
		}
		return nil, false, err
	}
	if previous != nil && explicit {
		controller, ok := robot.(robotCommander)
		if !ok || controller.ExecuteCommand(ctx, twinrobot.Command{Action: "stop"}).State != "completed" {
			cancel()
			robot.Close()
			return nil, false, errors.New("reconnected robot did not acknowledge Stop; previous command outcomes remain unresolved")
		}
	}
	session = &robotSession{robot: robot, serial: serial, commandReceipts: receipts}
	s.mu.Lock()
	if ctx.Err() != nil {
		s.mu.Unlock()
		cancel()
		robot.Close()
		return nil, false, ctx.Err()
	}
	// Old desktop sequence counters and candidate handles cannot target the
	// replacement controller. A desktop client must explicitly open it again.
	for handle, old := range s.robots {
		if old == previous {
			delete(s.robots, handle)
		}
	}
	if s.observers == nil {
		s.observers = map[string]*robotSession{}
	}
	s.observers[serial] = session
	published = true
	s.mu.Unlock()
	return session, true, nil
}

// Only a definitively dead, idle observer may be replaced. Running or unknown
// receipts are never converted to success, canceled, or a replayable empty map.
func retireDisconnectedCommands(session *robotSession, explicit bool) error {
	state := session.robot.Status()
	if !state.Disconnected || state.Moving {
		return errors.New("robot observer is not disconnected and idle")
	}
	if controller, ok := session.robot.(robotCommander); !ok || controller.CommandActive() {
		return errors.New("robot command is still active; stop it and resolve its receipt before reconnecting")
	}
	session.searchMu.Lock()
	searching := session.searchState == "searching"
	session.searchMu.Unlock()
	session.findMu.Lock()
	finding := session.find.State == "searching"
	session.findMu.Unlock()
	if searching || finding {
		return errors.New("robot search is still active; stop it before reconnecting")
	}
	session.commandMu.Lock()
	defer session.commandMu.Unlock()
	for _, receipt := range session.commandReceipts {
		switch receipt.result.State {
		case "completed", "failed", "rejected", "canceled", "superseded":
		case "running":
			return errors.New("a robot command is still finishing; stop it and wait for its receipt before reconnecting")
		default:
			if !explicit {
				return errors.New("a prior robot command outcome is still running or unknown; explicitly connect to stop and recover observations without replaying it")
			}
		}
	}
	session.commandRetired = true
	return nil
}

type commandSetup struct {
	cancel    context.CancelFunc
	exclusive bool // gesture preflight, manual control or idle operator cleanup
}

// Called with s.mu held.
func (s *Server) exclusiveSetupActive(serial string) bool {
	for setup := range s.commandSetups[serial] {
		if setup.exclusive {
			return true
		}
	}
	return false
}

func (s *Server) beginCommandSetup(ctx context.Context, serial string, exclusive bool) (context.Context, func()) {
	s.mu.Lock()
	if s.exclusiveSetupActive(serial) || (exclusive && len(s.commandSetups[serial]) > 0) || (!exclusive && s.manual[serial] != nil) {
		s.mu.Unlock()
		return nil, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	setup := &commandSetup{cancel: cancel, exclusive: exclusive}
	if s.commandSetups == nil {
		s.commandSetups = map[string]map[*commandSetup]struct{}{}
	}
	if s.commandSetups[serial] == nil {
		s.commandSetups[serial] = map[*commandSetup]struct{}{}
	}
	s.commandSetups[serial][setup] = struct{}{}
	s.mu.Unlock()
	return ctx, func() {
		cancel()
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.commandSetups[serial], setup)
		if len(s.commandSetups[serial]) == 0 {
			delete(s.commandSetups, serial)
		}
	}
}

func (s *Server) cancelCommandSetups(serial string) *manualObserver {
	s.mu.Lock()
	defer s.mu.Unlock()
	for setup := range s.commandSetups[serial] {
		setup.cancel()
	}
	m := s.manual[serial]
	if m != nil {
		// Fence late keypresses even when Stop overtakes them on the wire.
		// The old session stays available for Stop, receipts and release.
		m.stopped = true
		m.stops++
	}
	return m
}

func waitCommandMeasurements(ctx context.Context, robot robotControl, idle bool) error {
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(25 * time.Millisecond)
	defer poll.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		state := robot.Status()
		if state.Disconnected {
			return errors.New("robot disconnected while starting observations")
		}
		ready, reason := state.MeasurementsReady, state.ReadinessMessage
		if idle {
			ready, reason = state.IdleMeasurementsReady, state.IdleReadinessMessage
		}
		if ready {
			return nil
		}
		if reason == "" {
			reason = "waiting for fresh odometry and LiDAR"
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("fresh measurements did not arrive within three seconds: %s", reason)
		case <-poll.C:
		}
	}
}

func isObjectSearchAction(action string) bool {
	return action == "find_active" || action == "count_active"
}
