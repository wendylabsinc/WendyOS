package twin

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
)

func manualGateway(t *testing.T, conn grpc.ClientConnInterface) *Server {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Context: t.Context(), Store: store, Conn: conn}
	s.initialize()
	return s
}

func manualKey(id string) robotCommandRequest {
	return robotCommandRequest{Action: "manual_step", Step: "forward", Serial: "GO2ONE", ManualSession: id,
		RequestID: "one-keypress", Confirmed: true, DistanceMeters: .25}
}

func manualCall(s *Server, q robotCommandRequest) *httptest.ResponseRecorder {
	return setupCommandCall(s, s.Context, func(context.Context, string) (robotControl, error) {
		panic("manual operation attempted legacy controller startup")
	}, q)
}

func TestManualMCPSessionIsPassive(t *testing.T) {
	conn := &controlSensorConn{}
	s := manualGateway(t, conn)
	session, _ := testMCPSession(t, s)
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var verbs []any
	for _, tool := range list.Tools {
		if tool.Name == "robot_command" {
			props := tool.InputSchema.(map[string]any)["properties"].(map[string]any)
			verbs = props["action"].(map[string]any)["enum"].([]any)
		}
	}
	for _, action := range []string{"observe_manual", "manual_step", "release_manual"} {
		if !slices.Contains(verbs, any(action)) {
			t.Fatalf("missing operator action %s", action)
		}
	}
	call := func(q robotCommandRequest, wantOK bool) map[string]any {
		t.Helper()
		result, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: "robot_command", Arguments: q})
		if err != nil {
			t.Fatal(err)
		}
		envelope := result.StructuredContent.(map[string]any)
		if envelope["ok"] != wantOK {
			t.Fatal(envelope)
		}
		if !wantOK {
			return nil
		}
		return envelope["result"].(map[string]any)
	}
	status := robotCommandRequest{Serial: "GO2ONE", Action: "status"}
	open := robotCommandRequest{Serial: status.Serial, Action: "observe_manual"}
	call(status, false)
	call(robotCommandRequest{Serial: "unpaired", Action: open.Action}, false)
	out := call(open, true)
	id, _ := out["manual_session"].(string)
	state := out["snapshot"].(map[string]any)
	if id == "" || out["state"] != "completed" || out["idle_seconds"] != float64(60) || state["ArrivalTiming"] != true ||
		state["AllowUnobservedFloor"] != false || state["MeasurementsReady"] != false {
		t.Fatal(out)
	}
	if out := call(status, true); out["manual_session"] != nil || out["snapshot"] == nil {
		t.Fatal("status disclosed the manual handle or lost its snapshot", out)
	}
	call(open, false)
	call(robotCommandRequest{Action: "connect", Serial: status.Serial}, false)
	if s.gestureIdle(status.Serial, false) {
		t.Fatal("gesture admitted into a manual operation")
	}
	if _, err := s.openRobot(twinrobot.Request{Serial: status.Serial}, true, true); !errors.Is(err, ErrRobotBusy) {
		t.Fatal("competing room operator admitted", err)
	}
	if rejected := call(manualKey(id), true); rejected["state"] != "rejected" {
		t.Fatal("step was queued without fresh measurements", rejected)
	}
	call(robotCommandRequest{Serial: status.Serial, Action: "release_manual", ManualSession: id}, true)
	call(status, false)
	call(manualKey(id), false)
	if n := conn.commands.Load(); n != 0 {
		t.Fatalf("passive lifecycle issued %d robot commands", n)
	}
}

type manualStreamProbe struct {
	controlSensorConn
	streams atomic.Int32
	video   atomic.Bool
}

func (c *manualStreamProbe) NewStream(ctx context.Context, _ *grpc.StreamDesc, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
	return &manualDroppedStream{silentSensors: silentSensors{ctx: ctx}, probe: c}, nil
}

type manualDroppedStream struct {
	silentSensors
	probe     *manualStreamProbe
	observing bool
}

func (s *manualDroppedStream) SendMsg(msg any) error {
	q := msg.(*pb.UnitreeStreamRequest)
	if q.GetVideo() {
		s.probe.video.Store(true)
	}
	if slices.Contains(q.GetTopics(), sitenav.CloudTopic) {
		s.probe.streams.Add(1)
		s.observing = true
	}
	return nil
}

func (s *manualDroppedStream) RecvMsg(msg any) error {
	if s.observing {
		return io.EOF
	}
	return s.silentSensors.RecvMsg(msg)
}

func TestManualLostTelemetryCannotReconnect(t *testing.T) {
	conn := &manualStreamProbe{}
	s := manualGateway(t, conn)
	out, err := s.observeManual(s.Context, "GO2ONE")
	if err != nil {
		t.Fatal(err)
	}
	m := s.manual["GO2ONE"]
	waitSetupCondition(t, func() bool { return m.session.robot.Status().Disconnected })
	if got := manualCall(s, manualKey(out.ManualSession)); got.Code != 200 || !strings.Contains(got.Body.String(), "rejected") {
		t.Fatal(got.Body.String())
	}
	if err := s.releaseManual("GO2ONE", out.ManualSession); err != nil {
		t.Fatal(err)
	}
	if conn.streams.Load() != 1 || conn.video.Load() || conn.commands.Load() != 0 {
		t.Fatal("lost telemetry restarted, subscribed to video, or issued a command")
	}
}

func manualFixture(t *testing.T) (*Server, *manualObserver, *setupTestRobot) {
	t.Helper()
	s := manualGateway(t, &controlSensorConn{})
	r := &setupTestRobot{state: twinrobot.SiteRobotSnapshot{Pose: true, MeasurementsReady: true}}
	m := &manualObserver{id: "only-this-handle", session: &robotSession{serial: "GO2ONE", robot: r},
		cancel: func() {}, guard: func() error { return nil }, deadline: time.Now().Add(manualIdle)}
	s.manual = map[string]*manualObserver{"GO2ONE": m}
	m.timer = time.AfterFunc(manualIdle, func() { s.expireManual(m) })
	t.Cleanup(func() { m.timer.Stop() })
	return s, m, r
}

func TestManualStepsRequireExactSessionAndConfirmation(t *testing.T) {
	s, m, r := manualFixture(t)
	for index, change := range []func(*robotCommandRequest){
		func(q *robotCommandRequest) { q.ManualSession = "" },
		func(q *robotCommandRequest) { q.ManualSession = "previous-session" },
		func(q *robotCommandRequest) { q.Confirmed = false },
		func(q *robotCommandRequest) { q.Serial = "another" },
		func(q *robotCommandRequest) { q.Action = "forward" },
		func(q *robotCommandRequest) { q.Step = "navigate" },
		func(q *robotCommandRequest) { q.DistanceMeters = 1 },
		func(q *robotCommandRequest) { q.Degrees = 15 },
		func(q *robotCommandRequest) { q.Step = "turn"; q.DistanceMeters = 0; q.Degrees = 90 },
		func(q *robotCommandRequest) { q.LocalizeOnFloorGap = true },
		func(q *robotCommandRequest) { q.RequestID = "" },
		func(q *robotCommandRequest) { q.RequestID = "        " },
		func(q *robotCommandRequest) { q.RoomFrame = "room/one" },
	} {
		q := manualKey(m.id)
		change(&q)
		if got := manualCall(s, q); got.Code == 200 {
			t.Fatalf("case %d admitted %s", index, got.Body.String())
		}
	}
	if len(r.recorded()) != 0 {
		t.Fatal("invalid orders reached the controller")
	}
	q := manualKey(m.id)
	for _, step := range []string{"forward", "backward", "left", "right", "turn", "turn-right"} {
		q = manualKey(m.id)
		q.RequestID = "request-" + step
		q.Step = step
		if strings.HasPrefix(step, "turn") {
			q.Step = "turn"
			q.Degrees = 15
			if step == "turn-right" {
				q.Degrees = -15
			}
			q.DistanceMeters = 0
		}
		count := len(r.recorded())
		for range 2 {
			w := manualCall(s, q)
			if w.Code != 200 || !strings.Contains(w.Body.String(), "completed") {
				t.Fatal(w.Body.String())
			}
		}
		if recorded := r.recorded(); len(recorded) != count+1 || recorded[count] != q.manualOrder() {
			t.Fatal("did not execute exactly once", recorded)
		}
		stored, err := s.Store.savedCommand(q, false)
		if err != nil || stored == nil || stored.Request.ManualSession != "" {
			t.Fatal("missing receipt or live handle in history", err)
		}
	}
	q.Degrees = 15
	if got := manualCall(s, q); got.Code == 200 {
		t.Fatal("request ID reused for different step")
	}
	if err := s.releaseManual(q.Serial, m.id); err != nil {
		t.Fatal(err)
	}
	if got := manualCall(s, q); got.Code == 200 {
		t.Fatal("stale handle accepted")
	}
	if got := manualCall(s, robotCommandRequest{Action: "receipt", Serial: q.Serial, RequestID: q.RequestID}); got.Code != 200 || !strings.Contains(got.Body.String(), "completed") {
		t.Fatal(got.Body.String())
	}
}

func TestManualStepRequiresLivePreflight(t *testing.T) {
	for _, fault := range []string{"thermal", "moving", "stop", "disconnected", "pose", "measurements"} {
		t.Run(fault, func(t *testing.T) {
			s, m, r := manualFixture(t)
			switch fault {
			case "thermal":
				m.guard = func() error { return errors.New("temperature unavailable") }
			case "moving":
				r.state.Moving = true
			case "stop":
				r.state.StopUnconfirmed = true
			case "disconnected":
				r.state.Disconnected = true
			case "pose":
				r.state.Pose = false
			case "measurements":
				r.state.MeasurementsReady = false
			}
			lease := m.deadline
			w := manualCall(s, manualKey(m.id))
			if w.Code != 200 || !strings.Contains(w.Body.String(), "rejected") || len(r.recorded()) != 0 || m.deadline != lease {
				t.Fatal(w.Body.String(), r.recorded())
			}
			if fault == "moving" || fault == "stop" {
				if err := s.releaseManual("GO2ONE", m.id); err == nil || r.closed {
					t.Fatal("lost emergency Stop access")
				}
			}
			w = manualCall(s, robotCommandRequest{Action: "stop", Serial: "GO2ONE", RequestID: "stop-immediately"})
			if commands := r.recorded(); w.Code != 200 || len(commands) != 1 || commands[0].Action != "stop" {
				t.Fatal(w.Body.String(), commands)
			}
		})
	}
}

func TestManualIdleExpiryDoesNotInterruptStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, m, r := manualFixture(t)
		time.Sleep(45 * time.Second)
		if w := manualCall(s, robotCommandRequest{Action: "status", Serial: "GO2ONE"}); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		r.mu.Lock()
		r.state.StopUnconfirmed = true
		r.mu.Unlock()
		time.Sleep(16 * time.Second)
		synctest.Wait()
		if r.closed || s.manual["GO2ONE"] != m {
			t.Fatal("lost unacknowledged stop")
		}
		r.mu.Lock()
		r.state.StopUnconfirmed = false
		r.mu.Unlock()
		if w := manualCall(s, manualKey(m.id)); w.Code == 200 {
			t.Fatal("expired session accepted keypress")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if !r.closed || len(r.recorded()) != 0 || s.manual["GO2ONE"] != nil {
			t.Fatal("passive cleanup did not release idle session")
		}
	})
}

type manualBlockingDriver struct {
	*setupTestRobot
	started chan struct{}
}

func (d *manualBlockingDriver) ExecuteCommand(ctx context.Context, q twinrobot.Command) twinrobot.CommandResult {
	if q.Action == "stop" {
		return d.setupTestRobot.ExecuteCommand(ctx, q)
	}
	close(d.started)
	select {
	case <-ctx.Done():
		return twinrobot.CommandResult{State: "canceled", Message: ctx.Err().Error()}
	case <-time.After(2 * time.Second):
		return twinrobot.CommandResult{State: "timeout"}
	}
}

func TestManualStopPreemptsStepAndRejectsQueuedControl(t *testing.T) {
	s, m, r := manualFixture(t)
	driver := &manualBlockingDriver{setupTestRobot: r, started: make(chan struct{})}
	m.session.robot = driver
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- manualCall(s, manualKey(m.id)) }()
	select {
	case <-driver.started:
	case <-time.After(2 * time.Second):
		t.Fatal("manual step was never dispatched")
	}
	q := manualKey(m.id)
	q.RequestID = "another-key"
	if got := manualCall(s, q); got.Code == 200 {
		t.Fatal("simultaneous step was admitted")
	}
	if err := s.releaseManual(q.Serial, m.id); !errors.Is(err, ErrRobotBusy) {
		t.Fatal("passive cleanup interrupted a moving controller", err)
	}
	stop := manualCall(s, robotCommandRequest{Action: "stop", Serial: q.Serial, RequestID: "stop-while-moving"})
	if commands := r.recorded(); stop.Code != 200 || len(commands) != 1 || commands[0].Action != "stop" {
		t.Fatal(stop.Body.String(), commands)
	}
	if got := <-first; !strings.Contains(got.Body.String(), "canceled") {
		t.Fatal("keyboard order was not canceled", got.Body.String())
	}
	q.RequestID = "late-after-stop"
	if got := manualCall(s, q); got.Code == 200 || len(r.recorded()) != 1 {
		t.Fatal("stale keypress survived Stop", got.Body.String())
	}
	if err := s.releaseManual(q.Serial, m.id); err != nil {
		t.Fatal(err)
	}
}
