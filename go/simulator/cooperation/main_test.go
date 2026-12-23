package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/cli/a2a"
	"github.com/wendylabsinc/wendy/go/internal/cli/chat"
)

type fakeSimulator struct {
	mu              sync.Mutex
	generation      string
	tasks           map[string]simTask
	requests        []simRequest
	robots          []string
	stopCount       int
	block           bool
	sensor          bool
	air             bool
	blockAction     string
	invalidEvidence bool
	badLanding      bool
	actions         map[string]string
	target          Point
}

func newFake() *fakeSimulator {
	return &fakeSimulator{tasks: map[string]simTask{}, actions: map[string]string{}, target: Point{2, 1}}
}
func (f *fakeSimulator) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/api/start":
		f.generation = uuid.NewString()
		writeJSON(w, 200, map[string]any{"generation": f.generation})
		return
	case "/api/stop":
		f.generation = ""
		f.stopCount++
		for id, task := range f.tasks {
			if task.State == "running" {
				task.State = "cancelled"
				f.tasks[id] = task
			}
		}
		writeJSON(w, 200, map[string]any{"stopped": true})
		return
	case "/api/reset":
		writeJSON(w, 200, map[string]any{"reset": true})
		return
	case "/api/state":
		writeJSON(w, 200, map[string]any{"generation": f.generation, "epoch": 1, "time": 12.0})
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) >= 4 && parts[0] == "api" && parts[1] == "robots" && parts[3] == "task" {
		if len(parts) == 4 && r.Method == "POST" {
			var req simRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				tError(w, 400, err.Error())
				return
			}
			if req.Generation == "" || req.Generation != f.generation {
				tError(w, 409, "revoked generation")
				return
			}
			id := uuid.NewString()
			task := simTask{TaskID: id, State: "succeeded"}
			if f.block || req.Action == f.blockAction {
				task.State = "running"
			}
			if req.Action == "search" {
				task.Result, _ = json.Marshal(map[string]any{"target": f.target, "observation": map[string]any{"timestamp": time.Now().UTC(), "sensor": "sim-camera", "visible": true}})
			} else {
				task.Result = json.RawMessage(`{"confirmed":true}`)
			}
			if f.air {
				observation := map[string]any{"epoch": 1, "simulation_ns": int64(11_000_000_000), "sensor": "synthetic camera cone and ray fixture", "visible": true}
				if f.invalidEvidence {
					observation["epoch"] = 0
				}
				if f.sensor {
					observation["frame_record_id"] = "run/1"
					observation["pose_record_id"] = "run/2"
					observation["covariance_xy"] = [][]float64{{.001, 0}, {0, .001}}
				}
				if req.Action == "search" || req.Action == "inspect" || req.Action == "investigate" {
					task.Result, _ = json.Marshal(map[string]any{"target": f.target, "observation": observation})
				}
				if req.Action == "land" {
					task.Result, _ = json.Marshal(map[string]any{"landed": !f.badLanding, "acknowledged": true, "epoch": 1, "simulation_ns": int64(11_000_000_000), "transport": "MAVLink 2 UDP"})
				}
			}
			f.actions[id] = req.Action
			f.tasks[id] = task
			f.requests = append(f.requests, req)
			f.robots = append(f.robots, parts[2])
			writeJSON(w, 200, map[string]any{"task_id": id})
			return
		}
		if len(parts) >= 5 {
			task, ok := f.tasks[parts[4]]
			if !ok {
				tError(w, 404, "task")
				return
			}
			if len(parts) == 6 && parts[5] == "cancel" {
				task.State = "cancelled"
				f.tasks[task.TaskID] = task
			}
			writeJSON(w, 200, task)
			return
		}
	}
	tError(w, 404, "not found")
}
func tError(w http.ResponseWriter, status int, text string) {
	writeJSON(w, status, map[string]any{"error": text})
}
func setup(t *testing.T, f *fakeSimulator, dir string) (*Coordinator, *httptest.Server) {
	return setupMode(t, f, dir, "two_go2")
}
func setupMode(t *testing.T, f *fakeSimulator, dir, mode string) (*Coordinator, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(f.handler))
	cfg := defaults()
	cfg.MissionMode = mode
	cfg.SensorMode = f.sensor
	cfg.SimulatorURL = server.URL
	cfg.StateDir = dir
	cfg.TimeoutSeconds = 10
	c, err := NewCoordinator(cfg)
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	return c, server
}
func eventually(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition did not become true")
}

func TestProductionA2ADiscoveryCausalHandoffAndDurableRestart(t *testing.T) {
	f := newFake()
	dir := t.TempDir()
	c, sim := setup(t, f, dir)
	defer sim.Close()
	discovered := chat.DiscoverPeers(context.Background(), c.peers)
	if len(discovered) != 2 {
		t.Fatal(discovered)
	}
	for _, p := range discovered {
		if !p.Reachable || p.Embodiment.Kind != "simulated" || p.Embodiment.RobotType != "go2" {
			t.Fatal(p)
		}
	}
	mission, err := c.Start()
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return c.snapshot().State == "completed" || c.snapshot().State == "failed" })
	if final := c.snapshot(); final.State != "completed" {
		t.Fatalf("mission: %+v", final)
	}
	f.mu.Lock()
	requests := append([]simRequest(nil), f.requests...)
	robots := append([]string(nil), f.robots...)
	f.mu.Unlock()
	if len(requests) != 4 {
		t.Fatalf("wanted search, scout clear, inspector goto + inspect, got %v", requests)
	}
	if requests[0].Action != "search" || robots[0] != "scout" {
		t.Fatal(requests, robots)
	}
	for i, req := range requests {
		if req.Generation != mission.Generation || req.RequestID == "" {
			t.Fatal(req)
		}
		if robots[i] == "inspector" {
			if req.X == nil || *req.X != 1.2 || req.Y == nil || *req.Y != 1 {
				t.Fatalf("inspector did not consume scout coordinates: %+v", req)
			}
		}
	}
	c.mu.Lock()
	events := append([]Event(nil), c.events...)
	c.mu.Unlock()
	handoff := false
	for _, e := range events {
		if e.Kind == "a2a_send" && e.From == "scout" && e.To == "inspector" {
			handoff = true
			if e.TaskID == "" {
				t.Fatal(e)
			}
		}
	}
	if !handoff {
		t.Fatal("no actual Scout-to-Inspector A2A handoff")
	}
	scoutTasks := c.agents["scout"].service.Tasks()
	inspectorTasks := c.agents["inspector"].service.Tasks()
	if len(scoutTasks) != 1 || len(inspectorTasks) != 1 || scoutTasks[0].Status.State != a2a.Completed || inspectorTasks[0].Status.State != a2a.Completed {
		t.Fatal(scoutTasks, inspectorTasks)
	}
	c.Close()
	cfg := defaults()
	cfg.SimulatorURL = sim.URL
	cfg.StateDir = dir
	cfg.TimeoutSeconds = 10
	restarted, err := NewCoordinator(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if restarted.snapshot().State != "idle" {
		t.Fatal("mission resumed without Start")
	}
	if tasks := restarted.agents["inspector"].service.Tasks(); len(tasks) != 1 || tasks[0].ID != inspectorTasks[0].ID || tasks[0].Status.State != a2a.Completed {
		t.Fatal(tasks)
	}
}
func TestStopRevokesQueuedAndInFlightAuthority(t *testing.T) {
	f := newFake()
	f.block = true
	c, sim := setup(t, f, t.TempDir())
	defer sim.Close()
	defer c.Close()
	mission, err := c.Start()
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.requests) == 1 })
	stopped := c.Stop()
	if stopped.State != "stopped" {
		t.Fatal(stopped)
	}
	cmd := command{MissionID: mission.ID, RequestID: mission.ID + "/late", Generation: mission.Generation, Action: "scout"}
	raw, _ := json.Marshal(cmd)
	if _, err = c.runRobot(context.Background(), "scout", string(raw)); err == nil {
		t.Fatal("old authority executed after Stop")
	}
	eventually(t, func() bool {
		tasks := c.agents["scout"].service.Tasks()
		return len(tasks) == 1 && tasks[0].Status.State == a2a.Canceled
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.generation != "" || len(f.requests) != 1 || f.stopCount < 2 {
		t.Fatal(f.generation, f.requests, f.stopCount)
	}
}
func TestOutOfBoundsSensorResultCannotDelegateMotion(t *testing.T) {
	f := newFake()
	f.target = Point{99, 1}
	c, sim := setup(t, f, t.TempDir())
	defer sim.Close()
	defer c.Close()
	if _, err := c.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return c.snapshot().State == "failed" })
	if len(c.agents["inspector"].service.Tasks()) != 0 {
		t.Fatal("out-of-bounds target reached inspector")
	}
}
func TestLoopbackAndBrowserMutationBoundary(t *testing.T) {
	for _, raw := range []string{"http://192.168.1.1:8905", "https://127.0.0.1", "http://example.com", "http://127.0.0.1:8905/private", "http://user@127.0.0.1"} {
		if _, err := loopbackURL(raw); err == nil {
			t.Fatal(raw)
		}
	}
	f := newFake()
	c, sim := setup(t, f, t.TempDir())
	defer sim.Close()
	defer c.Close()
	for _, tc := range []struct {
		path, host, origin, body string
		status                   int
	}{{"/api/mission/start", "evil.example", "", "{}", 403}, {"/api/mission/start", "127.0.0.1:8906", "https://evil.example", "{}", 403}, {"/api/mission/start", "127.0.0.1:8906", "", "{} {}", 400}, {"/api/robots/scout/task", "127.0.0.1:8906", "", "{}", 405}} {
		req := httptest.NewRequest("POST", "http://"+tc.host+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Origin", tc.origin)
		result := httptest.NewRecorder()
		c.Handler().ServeHTTP(result, req)
		if result.Code != tc.status {
			t.Fatalf("%+v: %d %s", tc, result.Code, result.Body.String())
		}
	}
	for _, path := range []string{"/api/agents", "/api/events", "/api/mission", "/api/state"} {
		req := httptest.NewRequest("GET", "http://127.0.0.1:8906"+path, nil)
		out := httptest.NewRecorder()
		c.Handler().ServeHTTP(out, req)
		if out.Code != 200 {
			t.Fatal(path, out.Code, out.Body.String())
		}
	}
}
func TestValidationRejectsInvalidWorkspace(t *testing.T) {
	for _, timeout := range []int{181, 300} {
		cfg := defaults()
		cfg.TimeoutSeconds = timeout
		if err := cfg.validate(); err == nil {
			t.Fatalf("simulator-incompatible timeout %d accepted", timeout)
		}
	}
	cfgAtLimit := defaults()
	cfgAtLimit.TimeoutSeconds = 180
	if err := cfgAtLimit.validate(); err != nil {
		t.Fatal(err)
	}
	cfg := defaults()
	cfg.Bounds.XMax = cfg.Bounds.XMin
	if err := cfg.validate(); err == nil {
		t.Fatal("degenerate bounds accepted")
	}
	cfg = defaults()
	cfg.Robots = []string{"scout", "scout"}
	if err := cfg.validate(); err == nil {
		t.Fatal("duplicate robots accepted")
	}
}

func TestAirGroundRequiresSearchHandoffInspectionAndConfirmedLanding(t *testing.T) {
	f := newFake()
	f.air = true
	f.blockAction = "land"
	c, sim := setupMode(t, f, t.TempDir(), "air_ground")
	defer sim.Close()
	defer c.Close()
	discovered := chat.DiscoverPeers(context.Background(), c.peers)
	for _, peer := range discovered {
		expected := "go2"
		if peer.Peer == "scout" {
			expected = "drone"
		}
		if !peer.Reachable || peer.Embodiment.Kind != "simulated" || peer.Embodiment.RobotType != expected {
			t.Fatal(peer)
		}
	}
	mission, err := c.Start()
	if err != nil {
		t.Fatal(err)
	}
	if mission.Mode != "air_ground" {
		t.Fatal(mission)
	}
	eventually(t, func() bool {
		tasks := c.agents["inspector"].service.Tasks()
		return len(tasks) == 1 && tasks[0].Status.State == a2a.Completed
	})
	if c.snapshot().State != "running" {
		t.Fatalf("mission completed before landing: %+v", c.snapshot())
	}
	f.mu.Lock()
	landedTask := ""
	for id, action := range f.actions {
		if action == "land" {
			landedTask = id
			task := f.tasks[id]
			task.State = "succeeded"
			f.tasks[id] = task
		}
	}
	requests := append([]simRequest(nil), f.requests...)
	robots := append([]string(nil), f.robots...)
	f.mu.Unlock()
	if landedTask == "" {
		t.Fatal("Scout never requested landing")
	}
	for i, req := range requests {
		if robots[i] == "scout" && req.Action != "search" && req.Action != "land" {
			t.Fatalf("air scout received ground action: %+v", req)
		}
	}
	eventually(t, func() bool { return c.snapshot().State == "completed" || c.snapshot().State == "failed" })
	if final := c.snapshot(); final.State != "completed" {
		t.Fatal(final)
	}
	c.mu.Lock()
	events := append([]Event(nil), c.events...)
	c.mu.Unlock()
	var observed, delegated, landing uint64
	for _, event := range events {
		if event.Kind == "sim_result" && event.To == "scout" && event.Message == "search completed" {
			observed = event.Sequence
		}
		if event.Kind == "a2a_send" && event.From == "scout" && event.To == "inspector" {
			delegated = event.Sequence
		}
		if event.Kind == "landing_confirmed" {
			landing = event.Sequence
		}
	}
	if observed == 0 || delegated <= observed || landing <= delegated {
		t.Fatalf("causal evidence/handoff/landing order: %d %d %d", observed, delegated, landing)
	}
}

func TestAirGroundRejectsWrongEpochBeforeGroundDelegation(t *testing.T) {
	f := newFake()
	f.air = true
	f.invalidEvidence = true
	c, sim := setupMode(t, f, t.TempDir(), "air_ground")
	defer sim.Close()
	defer c.Close()
	if _, err := c.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return c.snapshot().State == "failed" })
	if len(c.agents["inspector"].service.Tasks()) != 0 {
		t.Fatal("ground task issued without valid air observation")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) != 1 || f.requests[0].Action != "search" {
		t.Fatal(f.requests)
	}
}

func TestAirGroundSuccessfulTaskWithoutLandingProofCannotCompleteMission(t *testing.T) {
	f := newFake()
	f.air = true
	f.badLanding = true
	c, sim := setupMode(t, f, t.TempDir(), "air_ground")
	defer sim.Close()
	defer c.Close()
	if _, err := c.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return c.snapshot().State == "failed" })
	if !strings.Contains(c.snapshot().Error, "TASK_STATE_FAILED") {
		t.Fatal(c.snapshot())
	}
	tasks := c.agents["scout"].service.Tasks()
	if len(tasks) != 1 || tasks[0].Status.State != a2a.Failed {
		t.Fatal(tasks)
	}
}

func TestAirGroundStopRevokesLandingAndGroundInvestigation(t *testing.T) {
	f := newFake()
	f.air = true
	f.blockAction = "land"
	c, sim := setupMode(t, f, t.TempDir(), "air_ground")
	defer sim.Close()
	defer c.Close()
	mission, err := c.Start()
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, r := range f.requests {
			if r.Action == "land" {
				return true
			}
		}
		return false
	})
	c.Stop()
	if c.snapshot().State != "stopped" {
		t.Fatal(c.snapshot())
	}
	stale := command{MissionID: mission.ID, RequestID: mission.ID + "/late", Generation: mission.Generation, Action: "scout"}
	raw, _ := json.Marshal(stale)
	if _, err := c.runRobot(context.Background(), "scout", string(raw)); err == nil {
		t.Fatal("revoked air task accepted")
	}
	eventually(t, func() bool { return c.agents["scout"].service.Tasks()[0].Status.State == a2a.Canceled })
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.generation != "" {
		t.Fatal("simulator generation survived Stop")
	}
	for _, task := range f.tasks {
		if task.State == "running" {
			t.Fatal("simulator task survived Stop", task)
		}
	}
}

func TestAirGroundEvidenceRejectsMissingStaleFutureAndWrongGeneration(t *testing.T) {
	f := newFake()
	f.air = true
	c, sim := setupMode(t, f, t.TempDir(), "air_ground")
	defer sim.Close()
	defer c.Close()
	f.mu.Lock()
	f.generation = "test-generation"
	f.mu.Unlock()
	cmd := command{Generation: "test-generation"}
	for _, evidence := range []string{`{}`, `{"epoch":1,"simulation_ns":-1,"sensor":"fixture"}`, `{"epoch":1,"simulation_ns":1000000000,"sensor":"fixture"}`, `{"epoch":1,"simulation_ns":13000000000,"sensor":"fixture"}`, `{"epoch":0,"simulation_ns":11000000000,"sensor":"fixture"}`} {
		if err := c.validateAirEvidence(context.Background(), cmd, json.RawMessage(evidence)); err == nil {
			t.Fatal("invalid evidence accepted", evidence)
		}
	}
	valid := json.RawMessage(`{"epoch":1,"simulation_ns":11000000000,"sensor":"fixture"}`)
	if err := c.validateAirEvidence(context.Background(), cmd, valid); err != nil {
		t.Fatal(err)
	}
	cmd.Generation = "old-generation"
	if err := c.validateAirEvidence(context.Background(), cmd, valid); err == nil {
		t.Fatal("old generation accepted")
	}
	cfg := defaults()
	cfg.MissionMode = "physical"
	if err := cfg.validate(); err == nil {
		t.Fatal("unknown mode accepted")
	}
}

func TestSensorMissionDelegatesEvidenceWithoutWaypointCoordinates(t *testing.T) {
	f := newFake()
	f.air = true
	f.sensor = true
	c, sim := setupMode(t, f, t.TempDir(), "air_ground")
	defer sim.Close()
	defer c.Close()
	if _, err := c.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return c.snapshot().State == "completed" || c.snapshot().State == "failed" })
	if c.snapshot().State != "completed" {
		t.Fatal(c.snapshot())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for i, r := range f.requests {
		if f.robots[i] == "inspector" {
			count++
			if r.Action != "investigate" || r.X != nil || r.Y != nil || r.Target == nil || *r.Target != f.target || len(r.Evidence) == 0 {
				t.Fatal(r)
			}
		}
	}
	if count != 1 {
		t.Fatal(f.requests)
	}
}

func TestSensorEvidenceRejectsMissingInputsAndInvalidCovariance(t *testing.T) {
	f := newFake()
	f.air = true
	f.sensor = true
	c, sim := setupMode(t, f, t.TempDir(), "air_ground")
	defer sim.Close()
	defer c.Close()
	f.mu.Lock()
	f.generation = "generation"
	f.mu.Unlock()
	cmd := command{Generation: "generation"}
	for _, cov := range []string{`null`, `[[1,0],[0,1]]`, `[[0.01,0.2],[0.2,0.01]]`, `[[0.01,0.001],[0,0.01]]`, `[[0,0],[0,0]]`} {
		raw := json.RawMessage(`{"epoch":1,"simulation_ns":11000000000,"sensor":"RGBD","frame_record_id":"a","pose_record_id":"b","covariance_xy":` + cov + `}`)
		if c.validateAirEvidence(context.Background(), cmd, raw) == nil {
			t.Fatal("accepted", string(raw))
		}
	}
	if c.validateAirEvidence(context.Background(), cmd, json.RawMessage(`{"epoch":1,"simulation_ns":11000000000,"sensor":"RGBD"}`)) == nil {
		t.Fatal("missing camera inputs accepted")
	}
}
