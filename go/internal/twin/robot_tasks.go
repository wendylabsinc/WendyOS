package twin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

const taskLease = 3 * time.Second

// Every step comes from one attended request. Renewal extends only supervision,
// never the deadline, list of tasks, room revision or original robot ownership.
type robotTask struct {
	Doorway      *robotTaskDoorway `json:"doorway,omitempty"`
	Query        string            `json:"query,omitempty"`
	Barks        int               `json:"barks,omitempty"`
	Destination  string            `json:"destination,omitempty"`
	EvidenceID   string            `json:"evidence_id,omitempty"`
	CameraTarget string            `json:"camera_target,omitempty"`
	Return       bool              `json:"return,omitempty"`
}
type robotTaskDoorway struct {
	LineUp  string `json:"line_up"`
	Through string `json:"through"`
}

type robotTaskRequest struct {
	Operation string      `json:"operation"`
	Handle    string      `json:"handle"`
	ID        string      `json:"id"`
	AreaClear bool        `json:"area_clear,omitempty"`
	Tasks     []robotTask `json:"tasks,omitempty"`
}

type robotTaskEvent struct {
	At       int64                       `json:"at_unix_ms"`
	Step     int                         `json:"step"`
	State    string                      `json:"state"`
	Message  string                      `json:"message"`
	Snapshot twinrobot.SiteRobotSnapshot `json:"snapshot"`
}

type robotTaskStatus struct {
	ID       string           `json:"id"`
	State    string           `json:"state"`
	Frame    string           `json:"frame"`
	Step     int              `json:"step"`
	Tasks    []robotTask      `json:"tasks"`
	Events   []robotTaskEvent `json:"events"`
	Deadline int64            `json:"deadline_unix_ms"`
	LeaseMS  int64            `json:"lease_ms"`
}

type robotTaskRun struct {
	mu      sync.Mutex
	status  robotTaskStatus
	request string
	lease   time.Time
	cancel  context.CancelFunc
	done    chan struct{}
}

func (run *robotTaskRun) snapshot() robotTaskStatus {
	run.mu.Lock()
	defer run.mu.Unlock()
	out := run.status
	out.Tasks = append([]robotTask(nil), out.Tasks...)
	out.Events = append([]robotTaskEvent(nil), out.Events...)
	out.LeaseMS = max(0, time.Until(run.lease).Milliseconds())
	return out
}

func (run *robotTaskRun) event(step int, state, message string, snapshot twinrobot.SiteRobotSnapshot) {
	run.mu.Lock()
	defer run.mu.Unlock()
	run.status.State, run.status.Step = state, step
	// This finite queue emits at most two events per task plus its terminal event.
	run.status.Events = append(run.status.Events, robotTaskEvent{time.Now().UnixMilli(), step, state, message, snapshot})
}

func validTasks(tasks []robotTask) error {
	if len(tasks) == 0 || len(tasks) > 5 {
		return errors.New("Choose one to five tasks.")
	}
	for _, task := range tasks {
		count := 0
		if task.Doorway != nil {
			count++
			if task.Doorway.LineUp == "" || task.Doorway.Through == "" {
				return errors.New("Choose the line-up and far-side camera destinations for the doorway.")
			}
		}
		if task.Query != "" {
			count++
			if normalizeObject(task.Query, 80) == "" {
				return errors.New("Describe each object in at most 80 printable characters.")
			}
		}
		if task.Barks < 0 || task.Barks > 3 {
			return errors.New("Choose zero to three arrival barks.")
		}
		if task.Return {
			count++
		}
		if task.Destination != "" {
			count++
		}
		if task.EvidenceID != "" {
			count++
		}
		if task.CameraTarget != "" {
			count++
		}
		if count != 1 || len(task.Destination) > 100 || len(task.EvidenceID) > 200 ||
			strings.ContainsAny(task.Destination, "\n\r\x00") {
			return errors.New("Each task needs one object query, named destination, camera target, object evidence ID, or return to start.")
		}
	}
	return nil
}

func (s *Server) robotTasks(w http.ResponseWriter, r *http.Request) {
	var q robotTaskRequest
	if !decode(w, r, &q, 8192) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.mu.Lock()
	session := s.robots[q.Handle]
	s.mu.Unlock()
	if session == nil {
		respond(w, nil, actionFailure("session_expired", "robot session expired"))
		return
	}
	session.operatorMu.RLock()
	defer session.operatorMu.RUnlock()
	s.mu.Lock()
	current := s.robots[q.Handle] == session
	s.mu.Unlock()
	if !current {
		respond(w, nil, actionFailure("session_expired", "robot session expired"))
		return
	}
	session.tasksMu.Lock()
	defer session.tasksMu.Unlock()
	run := session.tasks
	if q.Operation != "start" {
		run = session.taskRuns[q.ID]
		if run == nil {
			respond(w, nil, actionFailure("not_found", "Unknown task run."))
			return
		}
		switch q.Operation {
		case "status": // Inspection never renews authority.
		case "renew":
			run.mu.Lock()
			if run.status.State == "running" && time.Now().Before(run.lease) {
				run.lease = time.Now().Add(taskLease)
			} else if run.status.State == "running" {
				run.cancel()
			}
			run.mu.Unlock()
			s.mu.Lock()
			session.lastActivity = time.Now()
			s.mu.Unlock()
		case "stop":
			run.cancel()
		default:
			respond(w, nil, errors.New("Unknown task operation."))
			return
		}
		respond(w, run.snapshot(), nil)
		return
	}
	if !q.AreaClear || len(q.ID) < 8 || len(q.ID) > 100 {
		respond(w, nil, errors.New("Confirm the route is clear and supply a unique request ID."))
		return
	}
	if err := validTasks(q.Tasks); err != nil {
		respond(w, nil, err)
		return
	}
	encoded, _ := json.Marshal(q.Tasks)
	if previous := session.taskRuns[q.ID]; previous != nil {
		if previous.request != string(encoded) {
			respond(w, nil, actionFailure("request_id_conflict", "Task request ID was reused with different tasks."))
			return
		}
		respond(w, previous.snapshot(), nil)
		return
	}
	if run != nil {
		select {
		case <-run.done:
		default:
			respond(w, nil, ErrRobotBusy)
			return
		}
	}
	controller, ok := session.robot.(robotCommander)
	if !ok || controller.CommandActive() {
		respond(w, nil, ErrRobotBusy)
		return
	}
	session.searchMu.Lock()
	searching := session.searchState == "searching"
	session.searchMu.Unlock()
	session.findMu.Lock()
	finding := session.find.State == "searching"
	session.findMu.Unlock()
	if searching || finding {
		respond(w, nil, ErrRobotBusy)
		return
	}
	state := session.robot.Status()
	if !state.Ready || !state.Aligned || state.Moving || state.Disconnected || state.StopUnconfirmed {
		respond(w, nil, errors.New("A stopped, ready robot with a verified room position is required."))
		return
	}
	if _, err := s.Store.Frame(state.Frame); err != nil {
		respond(w, nil, err)
		return
	}
	if len(session.taskRuns) >= 64 {
		respond(w, nil, errors.New("Reconnect before starting more task runs."))
		return
	}
	parent := s.Context
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Minute)
	deadline, _ := ctx.Deadline()
	run = &robotTaskRun{request: string(encoded), lease: time.Now().Add(taskLease), cancel: cancel, done: make(chan struct{}),
		status: robotTaskStatus{ID: q.ID, State: "running", Frame: state.Frame, Tasks: append([]robotTask(nil), q.Tasks...), Deadline: deadline.UnixMilli()}}
	session.tasks = run
	if session.taskRuns == nil {
		session.taskRuns = make(map[string]*robotTaskRun)
	}
	session.taskRuns[q.ID] = run
	go s.executeTasks(ctx, session, controller, run, q.Handle, state)
	respond(w, run.snapshot(), nil)
}

func (s *Server) taskCommand(ctx context.Context, session *robotSession, start twinrobot.SiteRobotSnapshot, task robotTask) (twinrobot.Command, error) {
	state := session.robot.Status()
	if !state.Aligned || !state.Ready || state.Frame != start.Frame || state.CommandSequence != start.CommandSequence || state.OdometryEpoch != start.OdometryEpoch {
		return twinrobot.Command{}, errors.New("Robot ownership, alignment, odometry or readiness changed.")
	}
	room, err := s.Store.Frame(start.Frame)
	if err != nil {
		return twinrobot.Command{}, err
	}
	if task.EvidenceID != "" {
		return objectEvidenceCommand(session, task.EvidenceID)
	}
	if task.CameraTarget != "" {
		return s.cameraTargetCommand(ctx, session, start.Frame, task.CameraTarget)
	}
	target := RoomObject{X: start.X, Z: start.Z}
	if !task.Return {
		name, point, err := room.namedWaypoint(task.Destination)
		if err != nil {
			return twinrobot.Command{}, err
		}
		if name == "" {
			point, err = room.recognizedDestination(task.Destination)
			if err != nil {
				return twinrobot.Command{}, err
			}
		}
		target = point
	}
	return twinrobot.Command{Action: "navigate", Frame: start.Frame, X: target.X, Z: target.Z, MeasuredFloor: true}, nil
}

func (s *Server) executeTasks(ctx context.Context, session *robotSession, controller robotCommander, run *robotTaskRun, handle string, start twinrobot.SiteRobotSnapshot) {
	defer close(run.done)
	defer run.cancel()
	watchDone := make(chan struct{})
	defer close(watchDone)
	go func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-watchDone:
				return
			case <-ticker.C:
				run.mu.Lock()
				expired := !time.Now().Before(run.lease)
				run.mu.Unlock()
				s.mu.Lock()
				owned := s.robots[handle] == session
				s.mu.Unlock()
				state := session.robot.Status()
				_, frameErr := s.Store.Frame(start.Frame)
				if expired || !owned || frameErr != nil || !state.Aligned || state.Frame != start.Frame || state.CommandSequence != start.CommandSequence || state.OdometryEpoch != start.OdometryEpoch {
					run.cancel()
					return
				}
			}
		}
	}()
	for i, task := range run.status.Tasks {
		if ctx.Err() != nil {
			run.event(i, "canceled", "Task run stopped or supervision expired.", session.robot.Status())
			return
		}
		var result twinrobot.CommandResult
		if task.Query != "" {
			run.event(i, "running", "Finding "+task.Query, session.robot.Status())
			result = s.findTask(ctx, session, controller, start, task.Query)
		} else if task.Doorway != nil {
			line, err := s.cameraTargetCommand(ctx, session, start.Frame, task.Doorway.LineUp)
			if err != nil {
				run.event(i, "failed", err.Error(), session.robot.Status())
				return
			}
			through, err := s.cameraTargetCommand(ctx, session, start.Frame, task.Doorway.Through)
			if err != nil {
				run.event(i, "failed", err.Error(), session.robot.Status())
				return
			}
			distance := math.Hypot(line.X-through.X, line.Z-through.Z)
			if distance < .8 || distance > 2.4 {
				run.event(i, "failed", "Choose doorway points 0.8 to 2.4 metres apart.", session.robot.Status())
				return
			}
			for step, command := range []twinrobot.Command{line, through} {
				if step == 1 {
					var err error
					command, err = s.cameraTargetCommand(ctx, session, start.Frame, task.Doorway.Through)
					if err != nil {
						result = twinrobot.CommandResult{State: "rejected", Message: err.Error(), Snapshot: session.robot.Status()}
						break
					}
				}
				command.ExpectedCommandSequence = &start.CommandSequence
				command.ExpectedOdometryEpoch = &start.OdometryEpoch
				command.Doorway = step == 1
				message := "Lining up with doorway"
				if step == 1 {
					message = "Crossing doorway on measured clear floor"
				}
				run.event(i, "running", message, session.robot.Status())
				result = controller.ExecuteCommand(ctx, command)
				if result.State != "completed" {
					break
				}
			}
		} else {
			command, err := s.taskCommand(ctx, session, start, task)
			if err != nil {
				run.event(i, "failed", err.Error(), session.robot.Status())
				return
			}
			command.ExpectedCommandSequence = &start.CommandSequence
			command.ExpectedOdometryEpoch = &start.OdometryEpoch
			run.event(i, "running", fmt.Sprintf("Running task %d of %d", i+1, len(run.status.Tasks)), session.robot.Status())
			result = controller.ExecuteCommand(ctx, command)
		}
		if result.State != "completed" {
			state := "failed"
			if ctx.Err() != nil {
				state = "canceled"
			}
			run.event(i, state, result.Message, result.Snapshot)
			return
		}
		for bark := 0; bark < task.Barks; bark++ {
			state := session.robot.Status()
			if ctx.Err() != nil || state.CommandSequence != start.CommandSequence || state.OdometryEpoch != start.OdometryEpoch {
				run.event(i, "canceled", "Arrival action canceled.", state)
				return
			}
			speaker, ok := session.robot.(interface{ Bark() error })
			if !ok {
				run.event(i, "failed", "This robot cannot bark.", state)
				return
			}
			if err := speaker.Bark(); err != nil {
				run.event(i, "failed", err.Error(), state)
				return
			}
		}
		run.event(i, "running", "Task completed and Stop acknowledged.", result.Snapshot)
	}
	if ctx.Err() != nil {
		run.event(len(run.status.Tasks), "canceled", "Task run stopped.", session.robot.Status())
		return
	}
	run.event(len(run.status.Tasks), "completed", "All requested tasks completed.", session.robot.Status())
}
