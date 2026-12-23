package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/perception"
	"github.com/wendylabsinc/wendy/go/internal/cli/chat"
)

type incompleteProvider struct{ calls int }

type readOnlyProvider struct{}

func TestCameraMutationsUseAuthenticatedDeviceServiceAndRejectCrossOrigin(t *testing.T) {
	for _, route := range []string{"/vision/train", "/vision/calibration/start", "/vision/calibration/solve", "/vision/calibration/cancel", "/vision/references/build"} {
		t.Run(route, func(t *testing.T) {
			calls := 0
			sim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != "POST" || r.URL.Path != route || r.Header.Get("Authorization") != "Bearer device-token" {
					t.Errorf("unexpected camera request")
				}
				writeJSON(w, 200, map[string]string{"state": "running", "id": "on-device-job"})
			}))
			defer sim.Close()
			h := &house{cfg: config{simulator: sim.URL, token: "device-token"}, http: sim.Client()}
			for _, origin := range []string{"http://127.0.0.1:8956", "https://unrelated.example"} {
				r := httptest.NewRequest("POST", "http://127.0.0.1:8956/api"+route, strings.NewReader(`{}`))
				r.Header.Set("Origin", origin)
				w := httptest.NewRecorder()
				h.handler().ServeHTTP(w, r)
				if origin == "http://127.0.0.1:8956" && (w.Code != 200 || !strings.Contains(w.Body.String(), "on-device-job")) {
					t.Fatalf("request was not submitted: %s", w.Body.String())
				}
				if origin != "http://127.0.0.1:8956" && w.Code != 403 {
					t.Fatal("cross-origin request was admitted")
				}
			}
			if calls != 1 {
				t.Fatalf("unexpected device calls: %d", calls)
			}
		})
	}
}

func (readOnlyProvider) Stream(_ context.Context, _ []chat.Message, _ []chat.Tool, _ func(string)) (chat.Message, error) {
	return chat.Message{Role: "assistant", ToolCalls: []chat.ToolCall{{ID: "read", Name: "house_read", Arguments: json.RawMessage(`{}`)}}}, nil
}
func TestReadOnlyPlanDoesNotAuthorizeRobotOrApplianceCommands(t *testing.T) {
	h := &house{provider: readOnlyProvider{}}
	tools := &houseTools{house: h}
	if err := tools.prepare(context.Background(), "Which cameras are localized?"); err != nil {
		t.Fatal(err)
	}
	if !tools.planned || len(tools.conditions) != 0 {
		t.Fatal("read query became an action plan")
	}
	for _, name := range []string{"house_appliance", "robot_delegate", "app_create", "app_deploy", "house_learn"} {
		if tools.requestedTool(name) {
			t.Fatalf("read query authorized %s", name)
		}
		if _, err := tools.Execute(context.Background(), chat.ToolCall{Name: name, Arguments: json.RawMessage(`{}`)}); err == nil {
			t.Fatalf("read query executed %s", name)
		}
	}
}

func TestCameraEstimatesKeepAcquisitionEvidenceAndRejectMissingPoses(t *testing.T) {
	camera := cameraEstimate{ID: "camera", RunID: "run", Captured: float64(time.Now().UnixNano()) / 1e9,
		Status: "estimated", Pose: []float64{1, 2, .5}, Confidence: .95, Model: strings.Repeat("a", 64), Image: strings.Repeat("b", 64), Frame: "site-id/model-revision"}
	rows := cameraObservations(camera)
	if len(rows) != 6 {
		t.Fatalf("missing estimates: %+v", rows)
	}
	for _, row := range rows {
		if err := row.Validate(); err != nil {
			t.Fatal(err)
		}
		if !row.Uncertain || row.ModelVersion != camera.Model || row.Evidence[0].Retained || row.Origin != "simulated" {
			t.Fatalf("camera evidence overstated: %+v", row)
		}
	}
	camera.Status = "uncertain"
	if len(cameraObservations(camera)) != 3 {
		t.Fatal("uncertain camera emitted coordinates")
	}
	camera.Origin = "live"
	for _, row := range cameraObservations(camera) {
		if row.Origin != "inferred" || row.Evidence[0].Origin != "measured" || row.ClockDomain != "DEVICE_RECEIVE_TIME" {
			t.Fatalf("live input recorded as simulation: %+v", row)
		}
		if err := row.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	camera.Captured -= 6
	if len(cameraObservations(camera)) != 0 {
		t.Fatal("old image emitted fresh observations")
	}
}

func TestCompactObservationPreservesScanScopeAndUnknownPose(t *testing.T) {
	state := map[string]any{"domain": "simulation", "events": strings.Repeat("event", 10000),
		"vision": map[string]any{"status": "ready", "scope": "rendered tests, no live cameras",
			"site": map[string]any{"name": "Room", "reference_frames": 200, "reference_landmarks": 12000,
				"live_cameras": 0, "coordinate_frame": "site/revision", "archive_sha256": strings.Repeat("a", 64)},
			"cameras": []any{map[string]any{"id": "camera", "status": "uncertain", "pose": nil,
				"image_sha256": strings.Repeat("b", 64), "origin": "simulated"}}}}
	view := compactObservation(state)
	raw, err := json.Marshal(view)
	if err != nil || len(raw) > 1024 || strings.Contains(string(raw), "sha256") || strings.Contains(string(raw), "events") {
		t.Fatalf("observation exceeded its compact context: %s, %v", raw, err)
	}
	for _, value := range []string{`"live_cameras":0`, `"reference_landmarks":12000`, `"reference_frames":200`, `"pose":null`, `"coordinate_frame":"site/revision"`, `"origin":"simulated"`} {
		if !strings.Contains(string(raw), value) {
			t.Fatalf("missing localization fact %s in %s", value, raw)
		}
	}
}

func (p *incompleteProvider) Stream(_ context.Context, _ []chat.Message, _ []chat.Tool, _ func(string)) (chat.Message, error) {
	p.calls++
	if p.calls == 1 {
		return chat.Message{Role: "assistant", ToolCalls: []chat.ToolCall{{ID: "plan", Name: "house_plan", Arguments: json.RawMessage(`{"conditions":[{"property":"cup_location","target":"living_room_dropoff"}]}`)}}}, nil
	}
	return chat.Message{Role: "assistant", Content: "The cup was delivered."}, nil
}
func TestModelClaimCannotCompleteUnmetOutcome(t *testing.T) {
	sim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"cup": map[string]string{"location": "kitchen_pickup"}})
	}))
	defer sim.Close()
	h := &house{cfg: config{directory: t.TempDir(), simulator: sim.URL}, http: sim.Client(), provider: &incompleteProvider{}, turn: turn{ID: "test", State: "working"}}
	h.runTurn(context.Background(), "test", "Bring the cup", "generation")
	if h.turn.State != "failed" || len(h.turn.Checks) != 1 || h.turn.Checks[0].Met {
		t.Fatalf("unverified claim accepted: %+v", h.turn)
	}
}
func TestVerifiedTaskStopsBeforeAnotherModelAction(t *testing.T) {
	sim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"cup": map[string]string{"location": "living_room_dropoff"}})
	}))
	defer sim.Close()
	h := &house{cfg: config{simulator: sim.URL}, http: sim.Client()}
	base := &incompleteProvider{}
	provider := taskProvider{Provider: base, tools: &houseTools{house: h, planned: true,
		conditions: []condition{{Property: "cup_location", Target: "living_room_dropoff"}}}}
	message, err := provider.Stream(context.Background(), nil, houseToolList, func(string) {})
	if err != nil || len(message.ToolCalls) != 0 || base.calls != 0 {
		t.Fatalf("verified task requested another action: %+v, %v, calls=%d", message, err, base.calls)
	}
}
func TestEdgeContextRetainsRequestAndCompleteToolExchanges(t *testing.T) {
	messages := []chat.Message{{Role: "system", Content: "instructions"}, {Role: "user", Content: "original request"}}
	for _, id := range []string{"first", "second", "third", "fourth", "fifth"} {
		messages = append(messages, chat.Message{Role: "assistant", ToolCalls: []chat.ToolCall{{ID: id + "a"}, {ID: id + "b"}}},
			chat.Message{Role: "tool", ToolCallID: id + "a"}, chat.Message{Role: "tool", ToolCallID: id + "b"})
	}
	trimmed := compactHouseMessages(messages)
	if len(trimmed) >= len(messages) || trimmed[0].Content != "instructions" || trimmed[1].Content != "original request" {
		t.Fatalf("context was not bounded around the original request: %+v", trimmed)
	}
	calls := map[string]bool{}
	for _, message := range trimmed {
		for _, call := range message.ToolCalls {
			calls[call.ID] = true
		}
		if message.Role == "tool" && !calls[message.ToolCallID] {
			t.Fatalf("orphaned tool result: %s", message.ToolCallID)
		}
	}
}
func TestDelegatedDeliveryCompletesOrResumesTheCupSequence(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(map[bool]string{false: "pickup", true: "already-held"}[held], func(t *testing.T) {
			var actions []string
			sim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/state" {
					cup := map[string]string{"location": "kitchen_pickup", "held_by": ""}
					if held {
						cup["location"], cup["held_by"] = "helper", "helper"
					}
					writeJSON(w, 200, map[string]any{"enabled": true, "generation": "current", "cup": cup})
					return
				}
				var call map[string]string
				if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
					t.Error(err)
				}
				if call["generation"] != "current" || call["robot"] != "helper" {
					t.Errorf("lost command identity: %v", call)
				}
				actions = append(actions, call["action"]+" "+call["target"])
				writeJSON(w, 200, map[string]string{"state": "completed"})
			}))
			defer sim.Close()
			h := &house{cfg: config{simulator: sim.URL}, http: sim.Client()}
			command := skillCommand{Action: "deliver", Target: "living_room_dropoff", Generation: "current", RequestID: "delivery"}
			if _, err := h.runDelivery(context.Background(), "helper", command); err != nil {
				t.Fatal(err)
			}
			want := "navigate living_room_dropoff,place living_room_dropoff"
			if !held {
				want = "navigate kitchen_pickup,pick cup," + want
			}
			if strings.Join(actions, ",") != want {
				t.Fatalf("got %v, want %s", actions, want)
			}
			command.Generation = "revoked"
			if _, err := h.runDelivery(context.Background(), "helper", command); err == nil {
				t.Fatal("revoked delivery accepted")
			}
		})
	}
}
func TestPlanCannotBeWeakenedOrBypassed(t *testing.T) {
	h := &house{}
	tools := &houseTools{house: h}
	if _, err := tools.Execute(context.Background(), chat.ToolCall{Name: "house_appliance", Arguments: json.RawMessage(`{"name":"air_conditioner","on":true}`)}); err == nil {
		t.Fatal("action before plan accepted")
	}
	if _, err := tools.plan(json.RawMessage(`{"conditions":[{"property":"temperature_c","target":22}]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := tools.plan(json.RawMessage(`{"conditions":[]}`)); err == nil {
		t.Fatal("weakening accepted")
	}
}
func TestTrainingRequestCannotCommandRobotsOrAppliances(t *testing.T) {
	sim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected simulator mutation: %s %s", r.Method, r.URL.Path)
		}
		writeJSON(w, 200, map[string]any{})
	}))
	defer sim.Close()
	h := &house{cfg: config{directory: t.TempDir(), simulator: sim.URL}, http: sim.Client()}
	tools := &houseTools{house: h}
	if _, err := tools.plan(json.RawMessage(`{"conditions":[{"property":"trained_model","target":true},{"property":"published_app","target":true}]}`)); err != nil {
		t.Fatal(err)
	}
	listed, err := tools.ListTools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range listed {
		if tool.Name == "robot_delegate" || tool.Name == "house_appliance" || tool.Name == "app_deploy" {
			t.Fatalf("unrelated action offered: %s", tool.Name)
		}
	}
	for _, name := range []string{"robot_delegate", "house_appliance", "app_deploy"} {
		if _, err := tools.Execute(context.Background(), chat.ToolCall{Name: name, Arguments: json.RawMessage(`{}`)}); err == nil {
			t.Fatalf("undeclared action accepted: %s", name)
		}
	}
}
func TestGeneratedAppIsContainedAndSandboxed(t *testing.T) {
	h := &house{cfg: config{directory: t.TempDir()}}
	if _, err := h.publishApp(context.Background(), "../escape", "bad", "<html>"); err == nil {
		t.Fatal("escaping name accepted")
	}
	result, err := h.publishApp(context.Background(), "solar", "Solar power", "<h1>Solar power</h1><script>window.parent.postMessage('untrusted','*')</script>")
	if err != nil {
		t.Fatal(err)
	}
	metadata := result.(map[string]any)
	r := httptest.NewRequest("GET", "http://127.0.0.1:8956"+metadata["preview_url"].(string), nil)
	w := httptest.NewRecorder()
	h.handler().ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Security-Policy"), "sandbox allow-scripts") || strings.Contains(w.Header().Get("Content-Security-Policy"), "allow-same-origin") {
		t.Fatalf("missing isolation: %d %v", w.Code, w.Header())
	}
	info, err := os.Stat(filepath.Join(metadata["directory"].(string), "index.html"))
	if err != nil || info.Mode().Perm()&0044 != 0044 {
		t.Fatal("container non-root user cannot read generated app")
	}
	if metadata["container_deployed"] != false {
		t.Fatal("source creation claimed deployment")
	}
}
func TestBrowserRejectsCrossOriginMutation(t *testing.T) {
	h := &house{}
	r := httptest.NewRequest("POST", "http://127.0.0.1:8956/api/reset", strings.NewReader(`{}`))
	r.Header.Set("Origin", "https://unrelated.example")
	w := httptest.NewRecorder()
	h.handler().ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatalf("got %d", w.Code)
	}
}

func TestResetSerializesWithNewRequest(t *testing.T) {
	resetting, resume := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var paths []string
	sim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if r.URL.Path == "/reset" {
			close(resetting)
			<-resume
		}
		writeJSON(w, 200, map[string]string{"generation": "new-generation"})
	}))
	defer sim.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h := &house{cfg: config{directory: t.TempDir(), simulator: sim.URL}, http: sim.Client(), ctx: ctx}
	resetDone, startDone := make(chan struct{}), make(chan struct{})
	go func() { defer close(resetDone); _, _ = h.reset(context.Background()) }()
	<-resetting
	go func() { defer close(startDone); _, _ = h.start("A new request") }()
	select {
	case <-startDone:
		t.Error("start passed an unfinished reset")
	case <-time.After(20 * time.Millisecond):
	}
	close(resume)
	<-resetDone
	<-startDone
	mu.Lock()
	defer mu.Unlock()
	if len(paths) < 2 || paths[0] != "/stop" || paths[1] != "/reset" {
		t.Fatalf("unexpected ordering: %v", paths)
	}
}

func TestCaptureAcknowledgesDurableTimeline(t *testing.T) {
	stamp := time.Now()
	sim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"run_id": "test-run", "captured_at": float64(stamp.UnixNano()) / 1e9, "simulation_seconds": 1,
			"sensors": map[string]any{"solar_watts": 2400}, "cup": map[string]string{"location": "kitchen_pickup"}})
	}))
	defer sim.Close()
	ctx, cancel := context.WithCancel(context.Background())
	h := &house{cfg: config{directory: t.TempDir(), simulator: sim.URL}, http: sim.Client(), ctx: ctx}
	if err := h.openPerception(); err != nil {
		cancel()
		t.Fatal(err)
	}
	cancel()
	h.wg.Wait()
	defer h.perception.Close()
	if err := h.capture(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.recorded == 0 {
		t.Fatal("no durable timeline acknowledgement")
	}
	page, err := h.perception.Timeline(perception.TimelineQuery{Origin: "simulated", From: stamp.Add(-time.Minute), Until: stamp.Add(time.Minute), Limit: 10})
	if err != nil || len(page.Entries) == 0 {
		t.Fatalf("timeline missing: %v %v", page, err)
	}
}
