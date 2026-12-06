package twin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

type taskRobot struct {
	barks int
	robotControl
	mu       sync.Mutex
	state    twinrobot.SiteRobotSnapshot
	commands []twinrobot.Command
	execute  func(context.Context, twinrobot.Command) twinrobot.CommandResult
}

func (r *taskRobot) Bark() error { r.barks++; return nil }

func (r *taskRobot) Status() twinrobot.SiteRobotSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}
func (r *taskRobot) CommandActive() bool { return false }
func (r *taskRobot) ExecuteCommand(ctx context.Context, q twinrobot.Command) twinrobot.CommandResult {
	r.mu.Lock()
	r.commands = append(r.commands, q)
	r.mu.Unlock()
	if r.execute != nil {
		return r.execute(ctx, q)
	}
	return twinrobot.CommandResult{State: "completed", Snapshot: r.Status()}
}
func taskFixture(t *testing.T) (*Server, *taskRobot, func(robotTaskRequest) *httptest.ResponseRecorder) {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	saved, err := store.Put(room())
	if err != nil {
		t.Fatal(err)
	}
	frame := saved.Site.ID + "/" + saved.Site.ModelRevision
	if err = store.SaveWaypoint(frame, "Kitchen", RoomObject{X: 3, Z: 4}); err != nil {
		t.Fatal(err)
	}
	robot := &taskRobot{state: twinrobot.SiteRobotSnapshot{Ready: true, Aligned: true, Frame: frame, X: 1, Z: 2, CommandSequence: 12, OdometryEpoch: 7}}
	s := &Server{Store: store, Context: context.Background()}
	h := s.Handler()
	s.robots["operator"] = &robotSession{robot: robot}
	return s, robot, func(q robotTaskRequest) *httptest.ResponseRecorder {
		q.Handle = "operator"
		b, _ := json.Marshal(q)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/robot/tasks", bytes.NewReader(b)))
		return w
	}
}
func waitTask(t *testing.T, run *robotTaskRun) {
	t.Helper()
	select {
	case <-run.done:
	case <-time.After(2 * time.Second):
		t.Fatal("task did not stop")
	}
}
func TestTaskSequenceReturnAndReplay(t *testing.T) {
	s, robot, call := taskFixture(t)
	q := robotTaskRequest{Operation: "start", ID: "request-one", AreaClear: true, Tasks: []robotTask{{Destination: "Kitchen"}, {Return: true}}}
	if w := call(q); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	run := s.robots["operator"].tasks
	waitTask(t, run)
	if run.snapshot().State != "completed" {
		t.Fatal(run.snapshot())
	}
	if len(robot.commands) != 2 || robot.commands[0].X != 3 || robot.commands[1].X != 1 || robot.commands[1].Z != 2 {
		t.Fatal(robot.commands)
	}
	for _, c := range robot.commands {
		if !c.MeasuredFloor || c.ExpectedCommandSequence == nil || *c.ExpectedCommandSequence != 12 || *c.ExpectedOdometryEpoch != 7 {
			t.Fatal(c)
		}
	}
	if w := call(q); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	q.Tasks = []robotTask{{Return: true}}
	if w := call(q); w.Code != 400 {
		t.Fatal("changed retry accepted", w.Body.String())
	}
	if len(robot.commands) != 2 {
		t.Fatal("retry moved twice")
	}
}

func TestTaskDoorwayRechecksTargetAfterLineUp(t *testing.T) {
	s, robot, call := taskFixture(t)
	session := s.robots["operator"]
	frame := robot.state.Frame
	session.cameraTargets = map[string]cameraFloorTarget{
		"line": {view: cameraTargetView{frame: frame}, point: RoomObject{X: 1, Z: 2}, expires: time.Now().Add(time.Minute)},
		"far":  {view: cameraTargetView{frame: frame}, point: RoomObject{X: 2.5, Z: 2}, expires: time.Now().Add(time.Minute)},
	}
	robot.execute = func(_ context.Context, _ twinrobot.Command) twinrobot.CommandResult {
		session.cameraTargetMu.Lock()
		target := session.cameraTargets["far"]
		target.expires = time.Now().Add(-time.Second)
		session.cameraTargets["far"] = target
		session.cameraTargetMu.Unlock()
		return twinrobot.CommandResult{State: "completed", Snapshot: robot.Status()}
	}
	q := robotTaskRequest{Operation: "start", ID: "doorway-one", AreaClear: true, Tasks: []robotTask{{Doorway: &robotTaskDoorway{LineUp: "line", Through: "far"}}}}
	if w := call(q); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	waitTask(t, session.tasks)
	if session.tasks.snapshot().State != "failed" || len(robot.commands) != 1 {
		t.Fatal(session.tasks.snapshot(), robot.commands)
	}
}
func TestTaskArrivalBarksRequireCompletedMotion(t *testing.T) {
	for _, success := range []bool{false, true} {
		t.Run(fmt.Sprint(success), func(t *testing.T) {
			s, robot, call := taskFixture(t)
			robot.execute = func(_ context.Context, _ twinrobot.Command) twinrobot.CommandResult {
				state := "failed"
				if success {
					state = "completed"
				}
				return twinrobot.CommandResult{State: state, Snapshot: robot.Status()}
			}
			if w := call(robotTaskRequest{Operation: "start", ID: "arrival-one", AreaClear: true, Tasks: []robotTask{{Destination: "Kitchen", Barks: 2}}}); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			waitTask(t, s.robots["operator"].tasks)
			want := 0
			if success {
				want = 2
			}
			if robot.barks != want {
				t.Fatal(robot.barks)
			}
		})
	}
}
func TestTaskCancellationPreventsContinuation(t *testing.T) {
	for _, fault := range []string{"lease", "stop", "ownership", "epoch", "map", "disconnect", "failure"} {
		t.Run(fault, func(t *testing.T) {
			s, robot, call := taskFixture(t)
			entered := make(chan struct{})
			robot.execute = func(ctx context.Context, _ twinrobot.Command) twinrobot.CommandResult {
				close(entered)
				if fault == "failure" {
					return twinrobot.CommandResult{State: "failed", Message: "Stop unconfirmed"}
				}
				<-ctx.Done()
				return twinrobot.CommandResult{State: "canceled", Snapshot: robot.Status()}
			}
			q := robotTaskRequest{Operation: "start", ID: "request-one", AreaClear: true, Tasks: []robotTask{{Destination: "Kitchen"}, {Return: true}}}
			if w := call(q); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			run := s.robots["operator"].tasks
			<-entered
			switch fault {
			case "lease":
				run.mu.Lock()
				run.lease = time.Now().Add(-time.Second)
				run.mu.Unlock()
				call(robotTaskRequest{Operation: "renew", ID: q.ID})
			case "stop":
				call(robotTaskRequest{Operation: "stop", ID: q.ID})
			case "ownership":
				robot.mu.Lock()
				robot.state.CommandSequence++
				robot.mu.Unlock()
			case "epoch":
				robot.mu.Lock()
				robot.state.OdometryEpoch++
				robot.mu.Unlock()
			case "map":
				robot.mu.Lock()
				robot.state.Frame = "different"
				robot.mu.Unlock()
			case "disconnect":
				s.mu.Lock()
				delete(s.robots, "operator")
				s.mu.Unlock()
			}
			waitTask(t, run)
			if run.snapshot().State == "completed" || len(robot.commands) != 1 {
				t.Fatal(run.snapshot(), robot.commands)
			}
		})
	}
}
func TestTaskAdmissionAndInspectionDoNotRenew(t *testing.T) {
	s, robot, call := taskFixture(t)
	robot.execute = func(ctx context.Context, _ twinrobot.Command) twinrobot.CommandResult {
		<-ctx.Done()
		return twinrobot.CommandResult{State: "canceled"}
	}
	q := robotTaskRequest{Operation: "start", ID: "request-one", Tasks: []robotTask{{Return: true}}}
	if w := call(q); w.Code != 400 {
		t.Fatal("missing attendance accepted")
	}
	q.AreaClear = true
	if w := call(q); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	run := s.robots["operator"].tasks
	defer func() { run.cancel(); waitTask(t, run) }()
	run.mu.Lock()
	lease := run.lease
	run.mu.Unlock()
	if w := call(robotTaskRequest{Operation: "status", ID: q.ID}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	run.mu.Lock()
	same := run.lease.Equal(lease)
	run.mu.Unlock()
	if !same {
		t.Fatal("inspection renewed motion")
	}
	q.ID = "request-two"
	if w := call(q); w.Code == 200 {
		t.Fatal("concurrent run accepted")
	}
}
