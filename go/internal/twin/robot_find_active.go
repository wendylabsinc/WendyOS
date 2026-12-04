package twin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/chairsurvey"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

const activeObjectLimit = 5 * time.Minute
const activeObjectViewWait = 25 * time.Second
const objectSearchReplanWindow = 10 * time.Second

type activeObjectOwner interface {
	MeasureSurveyView(*twinrobot.SearchCameraView, [][4]float64) (chairsurvey.View, error)
	PlaceInSearchView(*twinrobot.SearchCameraView) (twinrobot.CameraPlacePosition, bool)
	searchMotionOwner
	DiscoveryStepToward(logical uint64, frame string, x, z float64) error
	ObjectSearchBacktrack(uint64) error
	SearchCameraView(int64, time.Time) (*twinrobot.SearchCameraView, error)
	CheckSearchCameraView(*twinrobot.SearchCameraView) error
	FinishSearchCameraView(*twinrobot.SearchCameraView, [4]float64) (twinrobot.ObjectTarget, error)
}
type activeObjectVision interface {
	placeVision
	locate(context.Context, []byte, string) ([4]float64, bool, error)
}
type activeObjectOwnerFactory func(context.Context, robotControl) (activeObjectOwner, error)
type activeObjectFrame struct {
	image []byte
	view  *twinrobot.SearchCameraView
}
type activeObjectJob struct {
	mu       sync.Mutex
	ctx      context.Context
	cancel   context.CancelFunc
	owner    activeObjectOwner
	vision   activeObjectVision
	request  robotCommandRequest
	progress twinrobot.ObjectSearchProgress
	result   twinrobot.CommandResult
	demandAt time.Time
	accepted map[string]bool
	frames   chan activeObjectFrame
}

func (session *robotSession) cancelActiveObject() {
	session.activeObjectMu.Lock()
	job := session.activeObject
	session.activeObjectMu.Unlock()
	if job != nil {
		job.cancel()
	}
}
func beginActiveObjectOwner(ctx context.Context, robot robotControl) (activeObjectOwner, error) {
	concrete, ok := robot.(interface {
		BeginLocalizationSearch(context.Context) (*twinrobot.LocalizationSearchOwner, error)
	})
	if !ok {
		return nil, errors.New("controller needs the bounded object-search update")
	}
	owner, err := concrete.BeginLocalizationSearch(ctx)
	if err != nil {
		return nil, err
	}
	return owner, nil
}
func (s *Server) prepareActiveObjectSearch(ctx context.Context, session *robotSession, q robotCommandRequest) (twinrobot.CommandResult, func()) {
	client := localVisionClient()
	setup, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	vision, err := selectGo2ObjectVision(setup, client, q.Model, groundingSocket)
	if err != nil {
		return twinrobot.CommandResult{State: "rejected", Message: err.Error(), Snapshot: session.robot.Status()}, nil
	}
	return s.prepareActiveObjectSearchUsing(ctx, session, q, vision, beginActiveObjectOwner)
}
func (s *Server) prepareActiveObjectSearchUsing(requestContext context.Context, session *robotSession, q robotCommandRequest, vision activeObjectVision, begin activeObjectOwnerFactory) (twinrobot.CommandResult, func()) {
	reject := func(err error) (twinrobot.CommandResult, func()) {
		return twinrobot.CommandResult{State: "rejected", Message: err.Error(), Snapshot: session.robot.Status()}, nil
	}
	if requestContext.Err() != nil {
		return reject(requestContext.Err())
	}
	if s.Context == nil || s.Context.Err() != nil {
		return reject(errors.New("robot gateway is unavailable"))
	}
	session.commandMu.Lock()
	pending := false
	for id, receipt := range session.commandReceipts {
		if id != q.RequestID && receipt.result.State == "running" {
			pending = true
		}
	}
	session.commandMu.Unlock()
	if pending {
		return reject(errors.New("another robot command is pending; resolve or stop it before searching"))
	}
	session.activeObjectMu.Lock()
	prior := session.activeObject
	session.activeObjectMu.Unlock()
	if prior != nil {
		prior.mu.Lock()
		active := prior.result.State == "running"
		prior.mu.Unlock()
		if active {
			return reject(errors.New("an object search is already active"))
		}
	}
	life, cancel := context.WithTimeout(s.Context, activeObjectLimit)
	stopRequestCancel := context.AfterFunc(requestContext, cancel)
	owner, err := begin(life, session.robot)
	if err != nil {
		stopRequestCancel()
		cancel()
		return reject(err)
	}
	job := &activeObjectJob{ctx: life, cancel: cancel, owner: owner, vision: vision, request: q, progress: twinrobot.ObjectSearchProgress{Query: strings.TrimSpace(q.Query), Viewpoints: 1}, accepted: map[string]bool{}, frames: make(chan activeObjectFrame, 1)}
	job.result = twinrobot.CommandResult{State: "running", Message: "Starting camera search. Go2 may turn and walk on measured clear floor. No saved room or alignment is required; finding an object will not approach it.", Snapshot: session.robot.Status()}
	if q.Action == "count_active" {
		job.result.Message = "Starting a room count from the Go2 camera. Checking up to six headings with turns in place."
	}
	progress := job.progress
	job.result.ObjectSearch = &progress
	session.activeObjectMu.Lock()
	session.activeObject = job
	session.activeObjectMu.Unlock()
	launch := func() {
		if !stopRequestCancel() || requestContext.Err() != nil {
			cancel()
			owner.Close()
			s.finishActiveObject(session, job, "canceled", "Object search canceled before startup.")
			return
		}
		go s.runActiveObject(session, job)
	}
	return job.result, launch
}
func (s *Server) objectProgress(session *robotSession, job *activeObjectJob, message string) {
	snapshot := session.robot.Status()
	job.mu.Lock()
	progress := job.progress
	result := twinrobot.CommandResult{State: "running", Message: message, Snapshot: snapshot, ObjectSearch: &progress}
	job.result = result
	updateActiveReceipt(session, job.request, result)
	job.mu.Unlock()
}
func (s *Server) finishActiveObject(session *robotSession, job *activeObjectJob, state, message string) {
	job.owner.Close()
	snapshot := session.robot.Status()
	job.mu.Lock()
	job.progress.ViewID = ""
	progress := job.progress
	result := twinrobot.CommandResult{State: state, Message: message, Snapshot: snapshot, ObjectSearch: &progress}
	job.result = result
	updateActiveReceipt(session, job.request, result)
	job.mu.Unlock()
	job.cancel()
}
func activeObjectError(job *activeObjectJob, err error) (string, string) {
	if errors.Is(err, twinrobot.ErrLocalizationSearchSuperseded) {
		return "superseded", "Object search was superseded by another robot command."
	}
	if errors.Is(job.ctx.Err(), context.DeadlineExceeded) {
		if job.request.Action == "count_active" {
			return "failed", "Room count reached its five-minute limit."
		}
		return "failed", "Object search reached its five-minute limit without finding the object."
	}
	if job.ctx.Err() != nil {
		return "canceled", "Object search was canceled."
	}
	return "failed", err.Error()
}

// A hint only selects which measured viewpoint to inspect after a camera miss.
type objectSearchHint struct {
	frame string
	place RoomObject
}

func (s *Server) objectSearchHint(state twinrobot.SiteRobotSnapshot, query string) *objectSearchHint {
	name := normalizeObject(query, 160)
	if !state.Aligned || state.Frame == "" || name == "" || s.Store == nil {
		return nil
	}
	var hint *objectSearchHint
	// Read just this label from the locked room, which may hold a large scan.
	_ = s.Store.withRoomFrame(state.Frame, func(entry *cachedRoom) error {
		if place, ok := entry.room.Objects[name]; ok {
			hint = &objectSearchHint{frame: state.Frame, place: place}
		}
		return nil
	})
	return hint
}

func (h *objectSearchHint) relative(state twinrobot.SiteRobotSnapshot) (distance, angle float64) {
	dx, dz := h.place.X-state.X, h.place.Z-state.Z
	return math.Hypot(dx, dz), math.Remainder(math.Atan2(-dz, dx)-state.Yaw, 2*math.Pi)
}

// Site yaw increases toward negative Z. Within half a search turn the camera
// already faces the sighting; select a closer viewpoint if one is needed.
func (h *objectSearchHint) next(state twinrobot.SiteRobotSnapshot) (turn int, useful bool) {
	if !state.Aligned || !state.Pose || state.Frame != h.frame {
		return 0, false
	}
	distance, angle := h.relative(state)
	if distance < .2 {
		return 0, false
	}
	if math.Abs(angle) > math.Pi/6+.03 {
		return int(math.Copysign(1, angle)), true
	}
	return 0, distance >= 1.2
}

func (s *Server) runActiveObject(session *robotSession, job *activeObjectJob) {
	defer job.cancel()
	fail := func(err error) {
		state, message := activeObjectError(job, err)
		s.finishActiveObject(session, job, state, message)
	}
	var survey chairsurvey.Survey
	var sequence uint64
	moves, turns, direction := 0, 0, 0
	preferTurn := false
	retreated := false
	hint := s.objectSearchHint(session.robot.Status(), job.progress.Query)
cameraViews:
	for {
		if err := job.owner.Check(); err != nil {
			fail(err)
			return
		}
		// Take each picture only at rest, after the previous movement settled.
		select {
		case <-job.ctx.Done():
			fail(job.ctx.Err())
			return
		case <-time.After(600 * time.Millisecond):
		}
		token := uuid.NewString()
		job.mu.Lock()
		job.progress.ViewID = token
		job.demandAt = time.Now()
		job.mu.Unlock()
		s.objectProgress(session, job, "Waiting for a fresh Go2 camera view to find "+job.progress.Query+".")
		timer := time.NewTimer(activeObjectViewWait)
		poll := time.NewTicker(100 * time.Millisecond)
		var frame activeObjectFrame
	frameWait:
		for {
			select {
			case <-job.ctx.Done():
				timer.Stop()
				poll.Stop()
				fail(job.ctx.Err())
				return
			case <-timer.C:
				poll.Stop()
				fail(errors.New("Camera frame did not arrive within 25 seconds; search stopped without another movement."))
				return
			case <-poll.C:
				if err := job.owner.Check(); err != nil {
					timer.Stop()
					poll.Stop()
					fail(err)
					return
				}
			case frame = <-job.frames:
				break frameWait
			}
		}
		timer.Stop()
		poll.Stop()
		job.mu.Lock()
		job.progress.Views++
		job.mu.Unlock()
		s.objectProgress(session, job, "Checking the Go2 camera with the local vision model.")
		thinking, done := context.WithTimeout(job.ctx, 90*time.Second)
		endInference := s.visionPriority.startSearch()
		box, seen, err := job.vision.locate(thinking, frame.image, job.progress.Query)
		endInference()
		done()
		if job.ctx.Err() != nil {
			fail(job.ctx.Err())
			return
		}
		if ownerErr := job.owner.Check(); ownerErr != nil {
			fail(ownerErr)
			return
		}
		var boxes [][4]float64
		if seen {
			boxes = append(boxes, box)
		}
		var multiple multipleObjectMatches
		if job.request.Action == "count_active" && errors.As(err, &multiple) {
			boxes = multiple
			err = nil
		}
		if err != nil {
			fail(fmt.Errorf("Local vision could not inspect the camera: %w", err))
			return
		}
		if err = job.owner.CheckSearchCameraView(frame.view); err != nil {
			fail(err)
			return
		}
		if p, valid := job.owner.PlaceInSearchView(frame.view); valid {
			s.labelSearchView(job.vision, frame.image, p)
		}
		if job.request.Action == "count_active" {
			trackChairs := chairsurvey.Supports(job.progress.Query)
			if trackChairs {
				view, err := job.owner.MeasureSurveyView(frame.view, boxes)
				if err != nil {
					fail(err)
					return
				}
				survey.Observe(view)
			}
			job.mu.Lock()
			// Receipts share snapshots of progress. Never mutate a published slice.
			job.progress.Counts = slices.Concat(job.progress.Counts, []int{len(boxes)})
			job.progress.Seen = job.progress.Seen || len(boxes) > 0
			job.mu.Unlock()
			if turns >= twinrobot.LocalizationTurnCount-1 {
				if trackChairs {
					summary := survey.Result(job.progress.Query)
					job.mu.Lock()
					job.progress.Survey = &summary
					job.mu.Unlock()
					s.rememberSurvey(summary)
				}
				s.finishActiveObject(session, job, "completed", "Finished checking six camera headings from this position.")
				return
			}
			sequence++
			if err := job.owner.Look(sequence, direction); err != nil {
				fail(err)
				return
			}
			turns++
			job.mu.Lock()
			job.progress.Turns = turns
			job.mu.Unlock()
			s.objectProgress(session, job, "Turning in place to count from another heading.")
			state, err := waitSearchMotion(job.ctx, job.owner, false)
			if err != nil {
				fail(err)
				return
			}
			if state.LookState != 2 {
				fail(errors.New(searchMotionStopMessage(state)))
				return
			}
			direction = state.LookDirection
			continue cameraViews
		}
		if seen {
			target, err := job.owner.FinishSearchCameraView(frame.view, box)
			if err != nil {
				fail(err)
				return
			}
			if !s.rememberMeasuredObject(job.progress.Query, target) {
				s.rememberVisualSighting(session.serial, job.progress.Query, frame.view.CapturedAt())
			}
			job.mu.Lock()
			job.progress.Seen = true
			job.progress.Box = box
			job.mu.Unlock()
			s.finishActiveObject(session, job, "completed", "Found "+job.progress.Query+" in the Go2 camera. Search stopped. Use a fresh camera check to establish a navigable approach.")
			return
		}
		if moves >= 3 && turns >= twinrobot.LocalizationTurnCount {
			fail(errors.New("Object was not seen within the bounded search: three nearby viewpoint moves and six turns. Go2 stopped."))
			return
		}
		if hint != nil {
			turn, useful := hint.next(job.owner.Status())
			if !useful || (turn != 0 && turns >= twinrobot.LocalizationTurnCount) || (turn == 0 && moves >= 3) {
				hint = nil
			} else {
				direction, preferTurn = turn, turn != 0
			}
		}
		var blocked, waitReason error
		var replanUntil time.Time
		recovering := false
		for {
			if waitReason != nil {
				if replanUntil.IsZero() {
					replanUntil = time.Now().Add(objectSearchReplanWindow)
				}
				state := job.owner.Status()
				s.objectProgress(session, job, "Waiting for fresh stationary measurements to recheck the next view. "+waitReason.Error())
				wait, cancel := context.WithDeadline(job.ctx, replanUntil)
				waitErr := waitObjectSearchScan(wait, job.owner, state.ScanReceivedUnixNanos, time.Time{}, recovering)
				cancel()
				if waitErr != nil {
					if errors.Is(waitErr, context.DeadlineExceeded) && job.ctx.Err() == nil && errors.Is(waitReason, twinrobot.ErrNoBacktrackTrail) {
						fail(fmt.Errorf("No safe viewpoint became available before the scan deadline. %w", waitReason))
						return
					}
					fail(fmt.Errorf("%v. %w", waitReason, waitErr))
					return
				}
				waitReason = nil
			}
			if moves < 3 && !preferTurn {
				sequence++
				message := "Moving to a nearby viewpoint on observed clear floor."
				if hint != nil {
					err = job.owner.DiscoveryStepToward(sequence, hint.frame, hint.place.X, hint.place.Z)
					if errors.Is(err, twinrobot.ErrDiscoveryBlocked) {
						hint = nil
						sequence++
						err = job.owner.DiscoveryStep(sequence)
					} else {
						message = "Checking a nearby viewpoint toward the object's last-seen location."
					}
				} else {
					err = job.owner.DiscoveryStep(sequence)
				}
				if err == nil {
					moves++
					s.objectProgress(session, job, message)
					state, err := waitSearchMotion(job.ctx, job.owner, true)
					if err != nil {
						fail(err)
						return
					}
					if state.DiscoveryState == 2 {
						job.mu.Lock()
						job.progress.Viewpoints++
						job.mu.Unlock()
						continue cameraViews
					}
					hint = nil
					blocked = errors.New(searchMotionStopMessage(state))
					if state.Moving || !state.MotionRecoveryAllowed || turns >= twinrobot.LocalizationTurnCount {
						fail(blocked)
						return
					}
					preferTurn, recovering = true, true
					s.objectProgress(session, job, "Viewpoint move stopped. Waiting for fresh measurements before checking another safe heading. "+blocked.Error())
					if err := waitObjectSearchRecovery(job.ctx, job.owner, state); err != nil {
						fail(err)
						return
					}
				} else if errors.Is(err, twinrobot.ErrObservationUnavailable) {
					waitReason = err
					continue
				} else if errors.Is(err, twinrobot.ErrDiscoveryBlocked) {
					blocked = err
				} else {
					fail(err)
					return
				}
			}
			if turns >= twinrobot.LocalizationTurnCount {
				fail(fmt.Errorf("Object was not seen; no further measured viewpoint is available: %v", blocked))
				return
			}

			sequence++
			err = job.owner.Look(sequence, direction)
			if hint != nil && errors.Is(err, twinrobot.ErrDiscoveryBlocked) {
				// A blocked turn toward a remembered object says nothing about
				// whether an ordinary forward search viewpoint is available.
				hint, direction, preferTurn = nil, 0, false
				continue cameraViews
			}
			// A previous turn fixes the preferred direction. Give the other side
			// a clearance check before concluding that rotation needs a retreat.
			if direction != 0 && errors.Is(err, twinrobot.ErrDiscoveryBlocked) {
				sequence++
				err = job.owner.Look(sequence, -direction)
			}
			if err == nil {
				turns++
				job.mu.Lock()
				job.progress.Turns = turns
				job.mu.Unlock()
				message := "Turning to inspect another camera view."
				if hint != nil {
					message = "Turning to check where the object was last seen."
				}
				s.objectProgress(session, job, message)
				state, err := waitSearchMotion(job.ctx, job.owner, false)
				if err != nil {
					fail(err)
					return
				}
				if state.LookState != 2 {
					fail(errors.New(searchMotionStopMessage(state)))
					return
				}
				direction = state.LookDirection
				preferTurn = false
				continue cameraViews
			}
			if errors.Is(err, twinrobot.ErrObservationUnavailable) {
				waitReason = err
				continue
			}
			if !errors.Is(err, twinrobot.ErrDiscoveryBlocked) {
				fail(err)
				return
			}
			if blocked != nil {
				err = fmt.Errorf("viewpoint: %v; turn: %w", blocked, err)
			}
			// One new scan can clear a viewpoint or heading even if the robot
			// has never walked and therefore has no trail to retrace.
			if replanUntil.IsZero() {
				waitReason = err
				continue
			}
			if retreated {
				fail(fmt.Errorf("Object was not seen and no safe next view is available: %w", err))
				return
			}
			sequence++
			if retreatErr := job.owner.ObjectSearchBacktrack(sequence); retreatErr != nil {
				err = fmt.Errorf("No safe next view. %v; retreat: %w", err, retreatErr)
				if errors.Is(retreatErr, twinrobot.ErrObservationUnavailable) || errors.Is(retreatErr, twinrobot.ErrNoBacktrackTrail) {
					waitReason = err
					continue
				}
				fail(err)
				return
			}
			retreated = true
			s.objectProgress(session, job, "Backing along the last measured approach to find room to turn.")
			state, err := waitSearchMotion(job.ctx, job.owner, true)
			if err != nil {
				fail(err)
				return
			}
			if state.DiscoveryState != 2 {
				fail(errors.New(searchMotionStopMessage(state)))
				return
			}
			// Inspect the stationary view before starting a turn in either direction.
			direction, preferTurn = 0, true
			break
		}
	}
}

func waitSearchMotion(ctx context.Context, owner searchMotionOwner, translation bool) (twinrobot.SiteRobotSnapshot, error) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return twinrobot.SiteRobotSnapshot{}, ctx.Err()
		case <-tick.C:
			if err := owner.Check(); err != nil {
				return twinrobot.SiteRobotSnapshot{}, err
			}
			state := owner.Status()
			if state.Disconnected {
				return state, errors.New(state.Message)
			}
			terminal := state.LookState
			if translation {
				terminal = state.DiscoveryState
			}
			if terminal == 3 || terminal == 2 && !state.Moving {
				return state, nil
			}
		}
	}
}

func waitObjectSearchRecovery(ctx context.Context, owner activeObjectOwner, stopped twinrobot.SiteRobotSnapshot) error {
	deadline, cancel := context.WithTimeout(ctx, objectSearchReplanWindow)
	defer cancel()
	return waitObjectSearchScan(deadline, owner, stopped.ScanReceivedUnixNanos, time.Now().Add(2*time.Second), true)
}

// Every fresh-scan replan goes through the controller's full preflight again.
// Only an interrupted motion needs recovery permission from an acknowledged Stop.
func waitObjectSearchScan(ctx context.Context, owner activeObjectOwner, after int64, notBefore time.Time, recovering bool) error {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("Object search ended without fresh stationary measurements: %w", ctx.Err())
		case <-tick.C:
			if err := owner.Check(); err != nil {
				return err
			}
			state := owner.Status()
			if state.Disconnected || state.Moving || recovering && !state.MotionRecoveryAllowed {
				return errors.New("Object search cannot resume after control or Stop confirmation was lost. " + searchMotionStopMessage(state))
			}
			if state.MeasurementsReady && state.ScanReceivedUnixNanos > after && !time.Now().Before(notBefore) {
				return ctx.Err()
			}
		}
	}
}

type activeObjectViewRequest struct {
	Serial     string `json:"serial"`
	RequestID  string `json:"request_id"`
	ViewID     string `json:"view_id"`
	Image      []byte `json:"image"`
	Received   int64  `json:"gateway_received_unix_nanos"`
	CameraMode string `json:"camera_mode"`
}

func (s *Server) activeObjectView(w http.ResponseWriter, r *http.Request) {
	var q activeObjectViewRequest
	if !decode(w, r, &q, 3<<20) {
		return
	}
	s.mu.Lock()
	session := s.observers[q.Serial]
	s.mu.Unlock()
	if session == nil {
		respond(w, nil, errors.New("object search session is unavailable"))
		return
	}
	session.activeObjectMu.Lock()
	job := session.activeObject
	session.activeObjectMu.Unlock()
	if job == nil || job.request.RequestID != q.RequestID || q.ViewID == "" {
		respond(w, nil, errors.New("camera view does not belong to this search"))
		return
	}
	job.mu.Lock()
	if job.accepted[q.ViewID] {
		result := job.result
		job.mu.Unlock()
		respond(w, result, nil)
		return
	}
	valid := job.result.State == "running" && job.progress.ViewID == q.ViewID
	after := job.demandAt
	job.mu.Unlock()
	if !valid {
		respond(w, nil, errors.New("camera view is no longer requested"))
		return
	}
	if q.CameraMode != "go2-front-native-1280x720" || len(q.Image) == 0 || len(q.Image) > 2<<20 {
		respond(w, nil, errors.New("send a bounded native Go2 camera JPEG"))
		return
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(q.Image))
	if err != nil || cfg.Width != 1280 || cfg.Height != 720 {
		respond(w, nil, errors.New("object search requires a native 1280x720 Go2 JPEG"))
		return
	}
	if _, err = jpeg.Decode(bytes.NewReader(q.Image)); err != nil {
		respond(w, nil, errors.New("invalid Go2 camera JPEG"))
		return
	}
	view, err := job.owner.SearchCameraView(q.Received, after)
	if err != nil {
		respond(w, nil, err)
		return
	}
	job.mu.Lock()
	if job.ctx.Err() != nil || job.result.State != "running" || job.progress.ViewID != q.ViewID {
		job.mu.Unlock()
		respond(w, nil, errors.New("camera demand expired during validation"))
		return
	}
	job.accepted[q.ViewID] = true
	job.progress.ViewID = ""
	progress := job.progress
	job.result.ObjectSearch = &progress
	job.result.Message = "Camera frame accepted; checking it with the local vision model."
	updateActiveReceipt(session, job.request, job.result)
	select {
	case job.frames <- activeObjectFrame{image: q.Image, view: view}:
	default:
		job.mu.Unlock()
		respond(w, nil, errors.New("camera view is already queued"))
		return
	}
	result := job.result
	job.mu.Unlock()
	respond(w, result, nil)
}
