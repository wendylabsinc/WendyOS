package twin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/twinaction"
	"github.com/wendylabsinc/wendy/go/internal/twincapture"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	"github.com/wendylabsinc/wendy/go/internal/twinvision"
	"google.golang.org/grpc"
)

var ErrRobotBusy = errors.New("robot is controlled by another session; close it or wait 15 seconds after it disconnects")

const desktopSequenceStride = uint64(1_000_000)

type robotSession struct {
	roomControl    *roomControlOwner // protected by Server.mu
	cameraTargetMu sync.Mutex
	cameraViews    map[string]cameraTargetView
	cameraTargets  map[string]cameraFloorTarget
	tasksMu        sync.Mutex
	tasks          *robotTaskRun
	taskRuns       map[string]*robotTaskRun
	// Drain requests from an old handle before handing its live observer to a new operator.
	operatorMu                 sync.RWMutex
	sequenceBase, lastReserved uint64                   // protected by Server.mu
	diagnostics                *localizationDiagnostics // protected by searchMu
	localizationCamera         *localizationCameraJob   // protected by searchMu
	activeObjectMu             sync.Mutex
	activeObject               *activeObjectJob
	objectMu                   sync.Mutex
	objectEvidence             map[string]objectEvidence
	commandMu                  sync.Mutex
	commandReceipts            map[string]robotCommandReceipt
	commandRetired             bool // protected by commandMu; forbids dispatch through a replaced observer
	robot                      robotControl
	serial                     string
	lastActivity               time.Time
	pendingMu                  sync.Mutex
	mappingFrame               twinrobot.MappingFrame // protected by pendingMu
	mappingPoints              map[[3]int]Point
	pending                    twinrobot.SiteFusionReport
	pendingFrame               string
	pendingSequence            uint64
	pendingRoot                uint64
	roomCamera                 *roomCameraAttempt // protected by searchMu
	searchMu                   sync.Mutex
	searchCancel               context.CancelFunc
	searchFrames               []string
	searchRoot                 uint64
	searchState, searchMessage string
	searchTurns, searchMoves   int
	searchPhase                string
	searchReport               json.RawMessage
	findMu                     sync.Mutex
	findCancel                 context.CancelFunc
	findRoot                   uint64
	find                       twinrobot.FindStatus
	findViews                  chan findView
}

func (session *robotSession) cancelFind() {
	session.findMu.Lock()
	defer session.findMu.Unlock()
	if session.findCancel != nil {
		session.findCancel()
	}
}

// Called with s.mu held. A fresh operator's polls and Stop must keep flowing
// even if a second viewer tries to open while a long request is in flight.
func (s *Server) hasLiveOperator(serial string) bool {
	if s.manual[serial] != nil {
		return true
	}
	for _, owner := range s.robots {
		if owner.serial == serial && (owner.lastActivity.IsZero() || time.Since(owner.lastActivity) < 15*time.Second) {
			return true
		}
	}
	return false
}

type Server struct {
	initializeOnce sync.Once
	G1             *G1Controller
	g1Camera       *robotSession
	capture        *twincapture.Recorder
	visionPriority visionPriority
	commandSetups  map[string]map[*commandSetup]struct{}
	manual         map[string]*manualObserver // serial-bound keyboard sessions, protected by mu

	Store        *Store
	Conn         grpc.ClientConnInterface
	Context      context.Context
	mu           sync.Mutex
	openMu       sync.Mutex
	robots       map[string]*robotSession
	observers    map[string]*robotSession
	people       People
	cameraMu     sync.Mutex
	cameras      map[string]*cameraAlignment
	cameraWorker chan struct{}
	cameraSolver func(context.Context, []byte, twinvision.Frame, [9]float64, int32, bool) (twinvision.Result, error)
	displayMu    sync.Mutex
	displayTrack *go2DisplayTrack
	roomReads    roomGo2Observations
	roomFeedMu   sync.Mutex
	roomFeeds    map[string]*roomGo2Feed
	previewMu    sync.Mutex
	previewFeed  *go2PreviewFeed
}

func (s *Server) initialize() {
	s.initializeOnce.Do(func() {
		s.robots = map[string]*robotSession{}
		s.observers = map[string]*robotSession{}
		s.cameras = map[string]*cameraAlignment{}
		s.cameraWorker = make(chan struct{}, 1)
	})
}

func (s *Server) Handler() http.Handler {
	s.initialize()
	mux := http.NewServeMux()
	s.registerRoomAttachments(mux)
	s.registerRoomFrames(mux)
	if s.capture != nil {
		s.capture.Register(mux)
	}
	mux.HandleFunc("GET /v1/rooms/{id}/go2", s.roomGo2)
	mux.HandleFunc("GET /v1/rooms/{id}/go2/camera", s.roomGo2Camera(twinvision.DecodeGo2PreviewJPEG))
	mux.HandleFunc("GET /v1/rooms/{id}/camera-pins", s.roomCameraPins)
	mux.HandleFunc("GET /v1/rooms/{id}/localization/{reading}", s.roomPoseHandler("http://127.0.0.1:8957"))
	mux.HandleFunc("POST /v1/robot/camera-target", s.cameraTargetRead)
	mux.HandleFunc("GET /v1/robot/localization-diagnostics", s.localizationDiagnostics)
	mux.HandleFunc("PUT /v1/rooms/{id}/localization-geometry", s.localizationGeometry)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /v1/rooms", func(w http.ResponseWriter, r *http.Request) { v, e := s.Store.List(); respondRoom(w, r, v, e) })
	mux.HandleFunc("GET /v1/rooms/{id}", func(w http.ResponseWriter, r *http.Request) {
		v, e := s.Store.Get(r.PathValue("id"))
		respondRoom(w, r, v, e)
	})
	mux.HandleFunc("GET /v1/rooms/{id}/state", func(w http.ResponseWriter, r *http.Request) {
		s.Store.respondState(w, r, r.PathValue("id"))
	})
	mux.HandleFunc("PUT /v1/rooms/{id}", func(w http.ResponseWriter, r *http.Request) {
		var v Room
		if !decode(w, r, &v, 190<<20) {
			return
		}
		if !strings.EqualFold(v.Site.ID, r.PathValue("id")) {
			respond(w, nil, errors.New("ID mismatch"))
			return
		}
		out, e := s.Store.Put(v)
		respond(w, out, e)
	})
	mux.HandleFunc("POST /v1/rooms/{id}/contributions", func(w http.ResponseWriter, r *http.Request) {
		var v Contribution
		if !decode(w, r, &v, 8<<20) {
			return
		}
		respond(w, struct{}{}, s.Store.Contribute(r.PathValue("id"), v))
	})
	mux.HandleFunc("POST /v1/rooms/{id}/references/import", func(w http.ResponseWriter, r *http.Request) {
		var input ReferenceImport
		if !decode(w, r, &input, 3<<20) {
			return
		}
		respond(w, struct{}{}, s.Store.ImportReferences(r.PathValue("id"), input))
	})
	mux.HandleFunc("POST /v1/rooms/{id}/people", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			ModelRevision string              `json:"modelRevision"`
			Observations  []PersonObservation `json:"observations"`
		}
		if !decode(w, r, &input, 1<<20) {
			return
		}
		frame := strings.ToLower(r.PathValue("id") + "/" + input.ModelRevision)
		var result []PersonTrack
		err := s.Store.withFrame(frame, func() error {
			var err error
			result, err = s.people.Update(frame, input.Observations, time.Now())
			return err
		})
		respond(w, result, err)
	})
	mux.HandleFunc("POST /v1/robot", s.robotRead)
	return mux
}
func decode(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		w.Header().Set(twinaction.ErrorCodeHeader, "invalid_argument")
		http.Error(w, e.Error(), 400)
		return false
	}
	if e := d.Decode(new(any)); e != io.EOF {
		w.Header().Set(twinaction.ErrorCodeHeader, "invalid_argument")
		http.Error(w, "expected one JSON value", 400)
		return false
	}
	return true
}
func actionFailure(code, message string) error {
	return &twinaction.Error{Code: code, Message: message}
}

func respond(w http.ResponseWriter, v any, e error) {
	if e != nil {
		code := 400
		var failure *twinaction.Error
		switch {
		case errors.As(e, &failure):
			w.Header().Set(twinaction.ErrorCodeHeader, failure.Code)
		case errors.Is(e, ErrConflict):
			code = http.StatusConflict
			w.Header().Set(twinaction.ErrorCodeHeader, "room_changed")
		case errors.Is(e, ErrRobotBusy):
			code = http.StatusConflict
			w.Header().Set(twinaction.ErrorCodeHeader, "robot_busy")
		case errors.Is(e, twinrobot.ErrLocalMapChanged):
			w.Header().Set(twinaction.ErrorCodeHeader, "map_changed")
		case errors.Is(e, twinrobot.ErrOperatorLease):
			w.Header().Set(twinaction.ErrorCodeHeader, "lease_expired")
		case errors.Is(e, twinrobot.ErrObservationUnavailable):
			w.Header().Set(twinaction.ErrorCodeHeader, "observation_unavailable")
		case errors.Is(e, context.DeadlineExceeded):
			w.Header().Set(twinaction.ErrorCodeHeader, "timeout")
		case errors.Is(e, context.Canceled):
			w.Header().Set(twinaction.ErrorCodeHeader, "cancelled")
		}
		http.Error(w, e.Error(), code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
func (s *Server) robotRead(w http.ResponseWriter, r *http.Request) {
	var q twinrobot.Request
	if !decode(w, r, &q, 16<<20) {
		return
	}
	if q.Operation != "observe" && q.Operation != "video" {
		http.Error(w, "Use the digital twin robot_session MCP tool for operator requests.", http.StatusGone)
		return
	}
	// A media reader must not reserve an operator sequence or renew a lease.
	s.runRobotRequest(w, r, twinrobot.Request{Operation: q.Operation, Serial: q.Serial, Handle: q.Handle})
}

func (s *Server) runRobotRequest(w http.ResponseWriter, r *http.Request, q twinrobot.Request) {
	var out twinrobot.Response
	var err error
	// Observers read the existing stream without acquiring or replacing control.
	if q.Operation == "observe" {
		s.mu.Lock()
		session := s.observers[q.Serial]
		s.mu.Unlock()
		if session == nil {
			respond(w, nil, errors.New("robot observation is not available"))
			return
		}
		out.Snapshot = session.robot.Status()
		respond(w, out, nil)
		return
	}
	if q.Operation == "open" {
		out.Handle, err = s.openRobot(q, q.PreserveRoomAlignment, false)
		respond(w, out, err)
		return
	}
	s.mu.Lock()
	session := s.robots[q.Handle]
	if session != nil && session.roomControl != nil && session.roomControl.handle == q.Handle {
		session = nil
	}
	s.mu.Unlock()
	if session == nil {
		respond(w, nil, actionFailure("session_expired", "robot session expired"))
		return
	}
	session.operatorMu.RLock()
	defer session.operatorMu.RUnlock()
	s.mu.Lock()
	if s.robots[q.Handle] != session {
		s.mu.Unlock()
		respond(w, nil, actionFailure("session_expired", "robot session expired"))
		return
	}
	if q.Operation != "video" {
		session.lastActivity = time.Now()
	}
	// Each order reserves a range for its asynchronous search steps and final Stop.
	remaining := (^uint64(0) - session.sequenceBase) / desktopSequenceStride
	if (q.Sequence != 0 && q.Sequence >= remaining) || q.MatchSequence > remaining {
		s.mu.Unlock()
		respond(w, nil, errors.New("sequence overflow"))
		return
	}
	if q.Sequence != 0 {
		q.Sequence = session.sequenceBase + q.Sequence*desktopSequenceStride
		if q.Operation != "local-destination" {
			session.lastReserved = max(session.lastReserved, q.Sequence+desktopSequenceStride-1)
		} else if q.Sequence <= session.lastReserved {
			s.mu.Unlock()
			respond(w, nil, twinrobot.ErrLocalMapChanged)
			return
		}
	}
	if q.MatchSequence != 0 {
		q.MatchSequence = session.sequenceBase + q.MatchSequence*desktopSequenceStride
	}
	if q.Operation == "close" {
		// Revoke immediately so a long request cannot delay the operator's Stop.
		// A new owner waits for all prior requests (including this release).
		delete(s.robots, q.Handle)
	}
	s.mu.Unlock()
	robot := session.robot

	switch q.Operation {
	case "align", "destination", "surface-destination", "localize", "confirm", "reset-localization":
		if _, e := s.Store.Frame(q.Frame); e != nil {
			respond(w, nil, e)
			return
		}
	}

	// Frame delivery and geometry negotiation never interrupt an order or renew motion.
	switch q.Operation {
	case "local-destination":
		if q.MapEpoch == nil {
			respond(w, nil, errors.New("Missing Go2 map epoch."))
			return
		}
		err = robot.LocalDestination(q.Sequence, *q.MapEpoch, sitenav.Point{X: q.X, Y: -q.Z}, q.Enabled)
		// A click from an obsolete floor map has no authority over a running job.
		if !errors.Is(err, twinrobot.ErrLocalMapChanged) {
			s.mu.Lock()
			session.lastReserved = max(session.lastReserved, q.Sequence+desktopSequenceStride-1)
			s.mu.Unlock()
			session.searchMu.Lock()
			if session.searchCancel != nil && session.searchRoot < q.Sequence {
				session.searchCancel()
			}
			session.searchMu.Unlock()
			session.findMu.Lock()
			if session.findCancel != nil && session.findRoot < q.Sequence {
				session.findCancel()
			}
			session.findMu.Unlock()
		}
		respond(w, out, err)
		return
	case "room-camera-frame":
		err = session.deliverRoomCamera(q)
		respond(w, out, err)
		return
	case "match-room", "search-room":
		out.GatewayDiscovery = q.ConfirmedFrameAvailable
		out.NeedsGeometry, err = s.startRoomLocalization(session, q)
		respond(w, out, err)
		return
	}
	finding := q.Operation == "find-poll" || q.Operation == "find-view"
	if q.Operation != "poll" && q.Operation != "video" && q.Operation != "search-poll" && q.Operation != "reset-localization" && !finding {
		session.searchMu.Lock()
		if session.searchCancel != nil {
			session.searchCancel()
		}
		session.searchMu.Unlock()
	}
	// Any other order, including Stop and a manual destination, ends a find.
	if q.Operation != "poll" && q.Operation != "video" && q.Operation != "search-poll" && !finding {
		session.cancelFind()
	}
	switch q.Operation {
	case "find":
		err = s.startFind(session, q)
	case "find-poll":
		session.findMu.Lock()
		out.Find = session.find
		session.findMu.Unlock()
	case "find-view":
		err = session.acceptFindView(q.View, q.Image)
	case "search":
		err = s.startSearch(session, q)
	case "search-poll":
		session.searchMu.Lock()
		out.SearchState = session.searchState
		out.SearchMessage = session.searchMessage
		out.SearchTurns = session.searchTurns
		out.SearchMoves = session.searchMoves
		out.SearchPhase = session.searchPhase
		out.Fusion = session.searchReport
		if camera := session.roomCamera; camera != nil && camera.root == session.searchRoot {
			out.CameraMessage = camera.message
			out.CameraDemand = camera.demand
			if camera.demand != 0 && camera.requestedAt.IsZero() {
				camera.requestedAt = time.Now()
			}
		}
		if job := session.localizationCamera; job != nil && job.request.RequestID == "" {
			job.mu.Lock()
			out.CameraMessage = job.progress.Message
			job.mu.Unlock()
		}
		if q.MatchSequence != 0 && q.MatchSequence != session.searchRoot {
			err = errors.New("position request superseded")
		}
		session.searchMu.Unlock()
	case "poll":
		if q.Enabled {
			out.Snapshot = robot.LocalMapSnapshot()
		} else {
			out.Snapshot = robot.Snapshot()
		}
	case "video":
		out.Video, err = robot.NextVideo()
	case "close":
		robot.ReleaseOperator()
	case "stop":
		robot.Stop(q.Sequence)
	case "reset-localization":
		err = s.resetLocalization(session, q)
		if err == nil {
			out.SearchMessage = "Position cleared. Find Go2 again."
		}
	case "start-room":
		room := Room{Site: Site{Version: 1, ID: uuid.NewString(), Name: "Go2 " + session.serial, ModelRevision: uuid.NewString(), MetresPerModelUnit: 1, Cameras: []json.RawMessage{}}}
		err = robot.StartRoomFromOdometry(q.Sequence, room.Site.ID+"/"+room.Site.ModelRevision)
		if err == nil {
			room, err = s.Store.Put(room)
			out.RoomID = room.Site.ID
		}
	case "align":
		if len(q.Fusion) == 0 {
			err = s.Store.withFrame(q.Frame, func() error {
				return robot.Align(q.Sequence, q.Frame, q.X, q.Z, q.Floor, q.Yaw)
			})
		} else {
			var geometry twinrobot.SiteFusionRequest
			if err = json.Unmarshal(q.Fusion, &geometry); err == nil {
				if _, err = s.Store.Frame(q.Frame); err == nil {
					if geometry.Frame != q.Frame {
						err = errors.New("room geometry frame mismatch")
					} else {
						err = s.Store.SaveLocalizationGeometry(geometry)
					}
					if err == nil {
						err = s.Store.withFrame(q.Frame, func() error {
							return robot.AlignWithGeometry(q.Sequence, q.Frame, q.X, q.Z, q.Floor, q.Yaw, geometry)
						})
					}
				}
			}
		}
	case "surface-destination":
		err = robot.SurfaceDestination(q.Sequence, q.Frame, q.X, q.Z, q.Floor, q.Enabled)
	case "destination":
		err = robot.Destination(q.Sequence, q.Frame, q.X, q.Z, q.Enabled)
	case "look":
		err = robot.Look(q.Sequence, q.Direction)
	case "timing":
		err = robot.SetArrivalTiming(q.Sequence, q.Enabled)
	case "underbody":
		err = robot.SetUnderBodyAllowance(q.Sequence, q.Enabled)
	case "floor":
		err = robot.SetAllowUnobservedFloor(q.Sequence, q.Enabled)
	case "localize":
		out.Candidates, err = robot.Localize(q.Sequence, q.Frame, q.Mesh)
	case "confirm":
		session.pendingMu.Lock()
		match := q.MatchSequence
		if session.pendingRoot == match {
			match = session.pendingSequence
		}
		err = s.Store.withFrame(q.Frame, func() error {
			return robot.ConfirmLocalization(q.Sequence, match, q.Frame, q.Index)
		})
		if err == nil && (session.pendingSequence == q.MatchSequence || session.pendingRoot == q.MatchSequence) && session.pendingFrame == q.Frame {
			err = s.Store.SaveReferences(q.Frame, session.serial, session.pending.Reference)
		}
		session.pendingMu.Unlock()
	case "fuse":
		var input twinrobot.SiteFusionRequest
		err = json.Unmarshal(q.Fusion, &input)
		if err == nil {
			var room Room
			room, err = s.Store.Frame(input.Frame)
			if err == nil {
				err = s.Store.SaveLocalizationGeometry(input)
			}
			if err == nil {
				input.Reference = room.References[session.serial]
				var report twinrobot.SiteFusionReport
				report, err = robot.FuseLocalization(q.Sequence, input)
				if err == nil {
					out.Fusion, err = json.Marshal(report)
					session.pendingMu.Lock()
					if q.Sequence > session.pendingSequence {
						session.pending = report
						session.pendingFrame = input.Frame
						session.pendingSequence = q.Sequence
						session.pendingRoot = q.Sequence
					}
					session.pendingMu.Unlock()
				}
			}
		}
	default:
		err = errors.New("unknown robot operation")
	}
	respond(w, out, err)
}

func (s *Server) openRobot(q twinrobot.Request, preserve, supervised bool) (string, error) {
	var out twinrobot.Response
	var err error
	s.openMu.Lock()
	defer s.openMu.Unlock()
	s.mu.Lock()
	if s.hasLiveOperator(q.Serial) || s.exclusiveSetupActive(q.Serial) {
		s.mu.Unlock()
		return "", ErrRobotBusy
	}
	previous := s.observers[q.Serial]
	s.mu.Unlock()
	if previous != nil {
		previous.operatorMu.Lock()
		defer previous.operatorMu.Unlock()
	}
	s.mu.Lock()
	if previous != nil {
		if controller, ok := previous.robot.(robotCommander); ok && controller.CommandActive() {
			s.mu.Unlock()
			return "", ErrRobotBusy
		}
	}
	if s.hasLiveOperator(q.Serial) {
		s.mu.Unlock()
		return "", ErrRobotBusy
	}
	if previous != nil && q.Frame != "" {
		state := previous.robot.Status()
		sameFrame := strings.EqualFold(state.Frame, q.Frame)
		if state.Aligned && !state.Disconnected && !sameFrame && preserve {
			// Localization can finish between observe and open. Keep the live
			// observer unless its room revision is obsolete. The open and
			// operator locks protect this handoff during the catalog read.
			s.mu.Unlock()
			_, err := s.Store.Frame(state.Frame)
			if err == nil {
				return "", errors.New("Go2's tracked room changed. Reconnect to open its current room.")
			}
			if !errors.Is(err, errRoomFrameChanged) && !errors.Is(err, fs.ErrNotExist) {
				return "", err
			}
			s.mu.Lock()
		}
		if state.Aligned && !state.Disconnected && sameFrame {
			// The gateway still tracks this exact room revision. Keep its live
			// odometry transform and give the new handle its own order numbers.
			previous.searchMu.Lock()
			searching := previous.searchState == "searching"
			previous.searchMu.Unlock()
			previous.findMu.Lock()
			finding := previous.find.State == "searching"
			previous.findMu.Unlock()
			if searching || finding {
				s.mu.Unlock()
				return "", ErrRobotBusy
			}
			base, e := previous.robot.ResumeOperator(q.Frame, previous.lastReserved)
			if e != nil {
				s.mu.Unlock()
				return "", e
			}
			for handle, owner := range s.robots {
				if owner == previous {
					delete(s.robots, handle)
				}
			}
			previous.sequenceBase, previous.lastReserved = base, base
			previous.lastActivity = time.Now()
			out.Handle = uuid.NewString()
			s.robots[out.Handle] = previous
			s.mu.Unlock()
			return out.Handle, nil
		}
	}
	for key, v := range s.robots {
		if v.serial == q.Serial {
			delete(s.robots, key)
		}
	}
	delete(s.observers, q.Serial)
	s.mu.Unlock()
	if previous != nil {
		previous.searchMu.Lock()
		if previous.searchCancel != nil {
			previous.searchCancel()
		}
		previous.searchMu.Unlock()
		previous.cancelFind()
		// Drain any mapping sample captured by the old operator before a new
		// session can reset that robot's persisted localization history.
		previous.pendingMu.Lock()
		previous.robot.Close()
		previous.pendingMu.Unlock()
	}

	var robot *twinrobot.SiteRobot
	if supervised {
		robot, err = twinrobot.OpenSupervised(s.Context, s.Conn, q.Serial, s.capture)
	} else {
		robot, err = twinrobot.Open(s.Context, s.Conn, q.Serial, s.capture)
	}
	if err == nil {
		out.Handle = uuid.NewString()
		s.mu.Lock()
		session := &robotSession{robot: robot, serial: q.Serial, lastActivity: time.Now()}
		s.robots[out.Handle] = session
		s.observers[q.Serial] = session
		s.mu.Unlock()
	}
	return out.Handle, err
}

// RunMapping keeps capturing when no renderer is connected. It must never call
// Snapshot: rendering polls alone renew the supervised movement lease.
func (s *Server) RunMapping() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.Context.Done():
			s.mu.Lock()
			for _, v := range s.observers {
				v.robot.Close()
			}
			s.mu.Unlock()
			return
		case <-ticker.C:
			rooms, e := s.Store.List()
			if e != nil {
				continue
			}
			s.mu.Lock()
			sessions := make([]*robotSession, 0, len(s.observers))
			for _, v := range s.observers {
				sessions = append(sessions, v)
			}
			s.mu.Unlock()
			for _, v := range sessions {
				s.contributeMapping(v, rooms)
			}
		}
	}
}

func (s *Server) contributeMapping(session *robotSession, rooms []Room) {
	// Reset holds this same lock across STOP, alignment invalidation and room
	// cleanup. A sample captured using the old alignment must finish before that
	// cleanup, never reappear afterward as a newly accepted contribution.
	session.pendingMu.Lock()
	defer session.pendingMu.Unlock()
	frame, seq, vertices := session.robot.MappingSample()
	if len(vertices) == 0 {
		return
	}
	for _, room := range rooms {
		if !strings.EqualFold(frame.Name, room.Site.ID+"/"+room.Site.ModelRevision) {
			continue
		}
		points := make([]Point, len(vertices))
		for i, p := range vertices {
			points[i] = Point{p.X, p.Y, p.Z}
		}
		c := Contribution{Source: "go2:" + session.serial, Sequence: seq, ModelRevision: room.Site.ModelRevision, Points: points}
		if !room.HasModel {
			_ = s.Store.Contribute(room.Site.ID, c)
			return
		}
		tracked := session.mappingPoints
		previous := session.mappingFrame
		var correct func([]Point) []Point
		if tracked == nil || previous.Name != frame.Name || previous.Epoch != frame.Epoch {
			tracked = make(map[[3]int]Point)
		} else if previous != frame {
			// Only re-register voxels contributed in this odometry frame.
			// A saved survey or an earlier session has a different origin.
			tracked = make(map[[3]int]Point, len(session.mappingPoints))
			correct = func(layer []Point) []Point {
				for i, p := range layer {
					if old, ok := session.mappingPoints[voxelKey(p)]; !ok || old != p {
						continue
					}
					local := previous.Alignment.ToRobot(sitenav.Point{X: p.X, Y: -p.Z})
					at := frame.Alignment.ToSite(local)
					p = Point{at.X, p.Y + frame.HeightOffset - previous.HeightOffset, -at.Y}
					layer[i] = p
					tracked[voxelKey(p)] = p
				}
				return layer
			}
		}
		if err := s.Store.contribute(room.Site.ID, c, correct); err == nil {
			for _, p := range points {
				tracked[voxelKey(p)] = p
			}
			session.mappingFrame, session.mappingPoints = frame, tracked
		}
		return
	}
}
