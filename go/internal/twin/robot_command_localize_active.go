package twin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

const activeLocalizationLimit = 5 * time.Minute

// Both chat searches use the same controller for bounded turns and viewpoints.
type searchMotionOwner interface {
	Status() twinrobot.SiteRobotSnapshot
	Look(uint64, int) error
	DiscoveryStep(uint64) error
	Check() error
	Close()
}

type activeSearchOwner interface {
	LookForLocalization(uint64, int) error
	TurnMeasurements() []twinrobot.SearchTurnMeasurement
	DiscoveryStepWithDiagnostics(uint64, *twinrobot.ViewpointDecision, bool) error
	searchMotionOwner
	FuseLocalization(uint64, twinrobot.SiteFusionRequest) (twinrobot.SiteFusionReport, error)
	ConfirmLocalization(uint64, uint64, string, int) error
	Stop(uint64)
}
type activeSearchOwnerFactory func(context.Context, robotControl) (activeSearchOwner, error)

func beginLocalizationSearchOwner(ctx context.Context, robot robotControl) (activeSearchOwner, error) {
	engine, ok := robot.(interface {
		BeginLocalizationSearch(context.Context) (*twinrobot.LocalizationSearchOwner, error)
	})
	if !ok {
		return nil, errors.New("This controller needs the movement-assisted localization update.")
	}
	return engine.BeginLocalizationSearch(ctx)
}

func beginPositionSearchOwner(ctx context.Context, robot robotControl) (activeSearchOwner, error) {
	engine, ok := robot.(interface {
		BeginPositionSearch(context.Context) (*twinrobot.LocalizationSearchOwner, error)
	})
	if !ok {
		return nil, errors.New("This controller needs the movement-assisted localization update.")
	}
	return engine.BeginPositionSearch(ctx)
}

// The desktop search sees the same operations but private logical sequences.
// The owner performs all checks under the engine lock and makes an old search's
// cleanup Stop harmless to a newer desktop/chat operator.
type ownedLocalizationRobot struct {
	diagnostics *localizationDiagnostics
	robotControl
	activeSearchOwner
	checkMu  sync.Mutex
	checkErr error
}

func (r *ownedLocalizationRobot) Status() twinrobot.SiteRobotSnapshot {
	state := r.activeSearchOwner.Status()
	if state.Disconnected {
		_ = r.Check()
	}
	return state
}

// Preserve the ownership failure before search's cleanup closes the owner.
// Otherwise Close's context cancellation would hide a newer operator command.
func (r *ownedLocalizationRobot) Check() error {
	r.checkMu.Lock()
	defer r.checkMu.Unlock()
	if r.checkErr == nil {
		r.checkErr = r.activeSearchOwner.Check()
	}
	return r.checkErr
}
func (r *ownedLocalizationRobot) FuseLocalization(seq uint64, input twinrobot.SiteFusionRequest) (twinrobot.SiteFusionReport, error) {
	report, err := r.activeSearchOwner.FuseLocalization(seq, input)
	reg := registrationDiagnostics{ObservationRevision: report.ObservationRevision, Accepted: report.Accepted, Rejected: report.Rejected, Candidates: len(report.Candidates), Message: report.Message}
	if err != nil {
		reg.Message = err.Error()
	}
	for _, fit := range report.Tracking.Fits {
		reg.Directions = append(reg.Directions, fit.Directions)
	}
	r.diagnostics.mu.Lock()
	r.diagnostics.heading().Registration = &reg
	r.diagnostics.mu.Unlock()
	return report, err
}
func (r *ownedLocalizationRobot) Look(seq uint64, direction int) error {
	return r.activeSearchOwner.LookForLocalization(seq, direction)
}

func (r *ownedLocalizationRobot) DiscoveryStep(seq, _ uint64) error {
	return r.discoveryStep(seq, false)
}

func (r *ownedLocalizationRobot) RecoverySidestep(seq, _ uint64) error {
	return r.discoveryStep(seq, true)
}

func (r *ownedLocalizationRobot) discoveryStep(seq uint64, sideOnly bool) error {
	var decision twinrobot.ViewpointDecision
	err := r.activeSearchOwner.DiscoveryStepWithDiagnostics(seq, &decision, sideOnly)
	if err != nil {
		decision.Error = err.Error()
	}
	r.diagnostics.mu.Lock()
	h := r.diagnostics.heading()
	h.Attempts++
	if h.First == nil {
		h.First = &decision
	} else {
		h.Latest = &decision
	}
	r.diagnostics.mu.Unlock()
	return err
}
func (r *ownedLocalizationRobot) ConfirmLocalization(seq, match uint64, frame string, index int) error {
	return r.activeSearchOwner.ConfirmLocalization(seq, match, frame, index)
}
func (r *ownedLocalizationRobot) Stop(seq uint64) {
	_ = r.Check()
	r.activeSearchOwner.Stop(seq)
}
func (r *ownedLocalizationRobot) Close() { r.activeSearchOwner.Close() }

func (s *Server) prepareActiveLocalization(requestContext context.Context, session *robotSession, q robotCommandRequest, controller robotCommander, begin activeSearchOwnerFactory) (twinrobot.CommandResult, func()) {
	reject := func(message string) (twinrobot.CommandResult, func()) {
		return twinrobot.CommandResult{State: "rejected", Message: message, Snapshot: session.robot.Status()}, nil
	}
	if err := requestContext.Err(); err != nil {
		return twinrobot.CommandResult{State: "canceled", Message: err.Error(), Snapshot: session.robot.Status()}, nil
	}
	if s.Context == nil || s.Context.Err() != nil {
		return reject("The robot gateway is unavailable.")
	}
	if controller.CommandActive() || session.robot.Status().Moving {
		return reject("A movement command is active. Resolve or stop it before starting movement-assisted localization.")
	}
	s.mu.Lock()
	pendingSetup := len(s.commandSetups[session.serial]) > 1
	s.mu.Unlock()
	session.commandMu.Lock()
	pendingCommand := false
	for id, receipt := range session.commandReceipts {
		if id != q.RequestID && receipt.result.State == "running" {
			pendingCommand = true
			break
		}
	}
	session.commandMu.Unlock()
	if pendingSetup || pendingCommand {
		return reject("Another robot command is pending. Resolve or stop it before starting movement-assisted localization.")
	}
	input, err := s.localizationInput(q.Destination, session.serial)
	if err != nil {
		return reject(err.Error())
	}
	input.Explore = true
	if err := input.PrepareGeometry(); err != nil {
		return reject(err.Error())
	}
	// A successful initial response acknowledges a bounded background search.
	// Transport recovery can only read its receipt, never restart the movement.
	ownerContext, cancelOwner := context.WithTimeout(s.Context, activeLocalizationLimit)
	stopRequestCancel := context.AfterFunc(requestContext, cancelOwner)
	owner, err := begin(ownerContext, session.robot)
	if err != nil {
		stopRequestCancel()
		cancelOwner()
		return reject(err.Error())
	}
	if requestContext.Err() != nil {
		stopRequestCancel()
		cancelOwner()
		owner.Close()
		return twinrobot.CommandResult{State: "canceled", Message: requestContext.Err().Error(), Snapshot: session.robot.Status()}, nil
	}
	session.searchMu.Lock()
	if session.searchState == "searching" {
		session.searchMu.Unlock()
		stopRequestCancel()
		cancelOwner()
		owner.Close()
		return reject("A position search is already active.")
	}
	record := &localizationDiagnostics{RequestID: q.RequestID, Frame: input.Frame, Started: time.Now().UTC(), State: "running", Headings: []headingDiagnostics{{}}}
	if len(input.Alternatives) > 0 {
		record.Frame = ""
		record.RoomFrames = input.Frames()
	}
	session.diagnostics = record
	session.searchRoot++
	root := session.searchRoot
	session.searchState, session.searchPhase, session.searchMessage = "searching", "matching", "Starting movement-assisted localization"
	session.searchTurns, session.searchMoves = 0, 0
	session.searchCancel = cancelOwner
	session.searchMu.Unlock()
	s.checkpointLocalization(session.serial, record, true)
	initial := twinrobot.CommandResult{State: "running", Message: "Movement-assisted localization started: matching current observations, then bounded turns and nearby viewpoints as needed. Go2 checks new headings for up to five minutes and may start up to three viewpoint moves. Stop cancels it; a running receipt is not confirmed alignment.", Snapshot: session.robot.Status()}
	if len(input.Alternatives) > 0 {
		initial.Message = fmt.Sprintf("Checking %d saved maps during this localization search. ", len(input.Alternatives)+1) + initial.Message
	}
	launch := func() {
		// Disarm synchronously before the HTTP handler returns and its context is
		// normally canceled. A canceled unacknowledged start never launches motion.
		if !stopRequestCancel() || requestContext.Err() != nil {
			cancelOwner()
			owner.Close()
			s.finishActiveLocalization(session, q, root, twinrobot.CommandResult{State: "canceled", Message: "Movement-assisted localization was canceled before startup.", Snapshot: session.robot.Status()})
			return
		}
		go s.runActiveLocalization(ownerContext, cancelOwner, session, q, root, input, owner, record)
	}
	return initial, launch
}

func (s *Server) runActiveLocalization(ctx context.Context, cancel context.CancelFunc, session *robotSession, q robotCommandRequest, root uint64, input twinrobot.SiteFusionRequest, owner activeSearchOwner, record *localizationDiagnostics) {
	defer cancel()
	if source, ok := owner.(interface{ BufferLocalizationVideo() func() }); ok {
		release := source.BufferLocalizationVideo()
		defer release()
	}
	var camera func(context.Context, time.Time) (*sitenav.VisualHint, bool)
	if cameraOwner, ok := owner.(localizationCameraOwner); ok {
		frames := input.Frames()
		nextFrame := 0
		camera = func(attempt context.Context, settledAt time.Time) (*sitenav.VisualHint, bool) {
			retry := false
			// One camera check can consume the viewpoint's entire deadline.
			// Start the next check with the next map in that case.
			for range frames {
				frame := frames[nextFrame]
				nextFrame = (nextFrame + 1) % len(frames)
				hint, again := s.matchLocalizationCamera(attempt, session, q, frame, cameraOwner, settledAt)
				retry = retry || again
				if hint != nil {
					hint.Frame = frame
					return hint, true
				}
				if attempt.Err() != nil {
					break
				}
			}
			return nil, retry
		}
	}
	// Search's cancel-on-completion applies only to its loop. Its separate owner
	// remains valid long enough to confirm the unique, corroborated candidate.
	searchContext, cancelSearch := context.WithCancel(ctx)
	defer cancelSearch()
	job := &robotSession{robot: &ownedLocalizationRobot{robotControl: session.robot, activeSearchOwner: owner, diagnostics: record}, serial: session.serial, searchRoot: 1, searchState: "searching", searchPhase: "matching"}
	done := make(chan struct{})
	go func() { defer close(done); s.searchWithCamera(searchContext, cancelSearch, job, 1, input, camera) }()
	progress := time.NewTicker(500 * time.Millisecond)
	defer progress.Stop()
	checkpoint := time.NewTicker(10 * time.Second)
	defer checkpoint.Stop()
	for {
		select {
		case <-checkpoint.C:
			s.checkpointLocalization(session.serial, record, false)
		case <-progress.C:
			turnSummary := record.updateTurns(owner.TurnMeasurements())
			job.searchMu.Lock()
			message, phase, turns, moves := job.searchMessage, job.searchPhase, job.searchTurns, job.searchMoves
			job.searchMu.Unlock()
			cameraProgress := localizationCameraProgress(session, q.RequestID)
			if cameraProgress != nil && (cameraProgress.State == "waiting" || cameraProgress.State == "matching") {
				message, phase = cameraProgress.Message, "matching"
			}
			session.searchMu.Lock()
			if session.searchRoot == root {
				session.searchMessage, session.searchPhase = message, phase
				session.searchTurns, session.searchMoves = turns, moves
			}
			session.searchMu.Unlock()
			updateActiveReceipt(session, q, twinrobot.CommandResult{LocalizationCamera: cameraProgress, State: "running", Message: activeLocalizationProgress(ctx, message, turns, moves) + turnSummary, Snapshot: session.robot.Status()})
		case <-done:
			result := s.concludeActiveLocalization(ctx, job, input, owner)
			owner.Close()
			result.Message += record.updateTurns(owner.TurnMeasurements())
			result.Snapshot = session.robot.Status()
			result.LocalizationCamera = localizationCameraProgress(session, q.RequestID)
			s.finishActiveLocalization(session, q, root, result)
			return
		}
	}
}

func activeLocalizationProgress(ctx context.Context, message string, turns, moves int) string {
	text := fmt.Sprintf("Movement-assisted localization: %s · Commands started (turns %d, viewpoint moves %d).", message, turns, moves)
	if deadline, ok := ctx.Deadline(); ok {
		// Update a stationary wait every thirty seconds without flooding chat on
		// every receipt poll. This is an upper bound, never a renewed deadline.
		remaining := max(0, int((time.Until(deadline)+30*time.Second-time.Nanosecond)/(30*time.Second))*30)
		text += fmt.Sprintf(" At most %d seconds remain in this search.", remaining)
	}
	return text
}

func (s *Server) concludeActiveLocalization(ctx context.Context, job *robotSession, input twinrobot.SiteFusionRequest, owner activeSearchOwner) twinrobot.CommandResult {
	result := func(state, message string) twinrobot.CommandResult {
		return twinrobot.CommandResult{State: state, Message: message}
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			job.searchMu.Lock()
			reason := job.searchMessage
			job.searchMu.Unlock()
			return result("failed", "Movement-assisted localization reached its five-minute limit without confirming an alignment. "+reason)
		}
		return result("canceled", "Movement-assisted localization was canceled.")
	}
	if err := job.robot.(*ownedLocalizationRobot).Check(); errors.Is(err, twinrobot.ErrLocalizationSearchSuperseded) {
		return result("superseded", err.Error())
	}
	job.searchMu.Lock()
	state, message := job.searchState, job.searchMessage
	job.searchMu.Unlock()
	if state != "complete" {
		return result("failed", message)
	}
	job.pendingMu.Lock()
	report, frame, match := job.pending, job.pendingFrame, job.pendingSequence
	job.pendingMu.Unlock()
	if !report.HasUniqueFit() || !input.ContainsFrame(frame) {
		return result("rejected", "The search did not produce one reliable position. No alignment was confirmed.")
	}
	err := s.Store.withFrame(frame, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := owner.Check(); err != nil {
			return err
		}
		return owner.ConfirmLocalization(match+1, match, frame, 0)
	})
	if err != nil {
		if ctx.Err() != nil {
			return result("canceled", ctx.Err().Error())
		}
		if errors.Is(err, twinrobot.ErrLocalizationSearchSuperseded) {
			return result("superseded", err.Error())
		}
		return result("rejected", "The candidate could not be confirmed: "+err.Error())
	}
	snapshot := job.robot.Status()
	if !snapshot.Aligned || snapshot.Frame != frame {
		return result("failed", "The controller did not confirm the selected room alignment.")
	}
	message = "Go2's position was confirmed after movement-assisted localization."
	if len(input.Alternatives) > 0 {
		message = fmt.Sprintf("I found my position in room %s after checking %d saved maps.", strings.SplitN(frame, "/", 2)[0], len(input.Alternatives)+1)
	}
	if err := s.Store.SaveReferences(frame, job.serial, report.Reference); err != nil {
		message += " The alignment is active, but its reference observations could not be saved: " + err.Error()
	}
	return result("completed", message)
}

func (s *Server) finishActiveLocalization(session *robotSession, q robotCommandRequest, root uint64, result twinrobot.CommandResult) {
	var checkpoint *localizationDiagnostics
	session.searchMu.Lock()
	if session.searchRoot == root {
		if d := session.diagnostics; d != nil && d.RequestID == q.RequestID {
			d.mu.Lock()
			d.State, d.Message = result.State, result.Message
			d.mu.Unlock()
			checkpoint = d
		}
		session.searchState = "failed"
		if result.State == "completed" {
			session.searchState = "complete"
		}
		session.searchMessage = result.Message
		session.searchPhase = ""
		session.searchCancel = nil
	}
	session.searchMu.Unlock()
	session.recordCommandResult(q, result, checkpoint)
}
