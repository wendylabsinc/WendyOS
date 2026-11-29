package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/chairsurvey"
	"github.com/wendylabsinc/wendy/go/internal/twin"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGeneralChatRecallsPriorSurveyWithoutANewCameraCheck(t *testing.T) {
	tool := Tool{Name: "robot_status", Parameters: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"serial":{"type":"string"}},"required":["query"]}`)}
	base := &commandMetadataExecutor{engineTestExecutor: &engineTestExecutor{tools: []Tool{tool}}}
	status := `{"survey_query":"chair","snapshot":{"Frame":"r/1","Aligned":true,"Pose":true,"MeasurementsReady":true,"Yaw":1.5707963268},"last_survey":{"frame":"r/1","query":"chairs","visible":1,"resolved":true,"seen_at":"2026-11-01T12:30:00Z","positions":[{"x":2,"z":0}]}}`
	base.runResult = func(_ context.Context, call ToolCall) (ToolResult, error) {
		var a struct{ Query, Serial string }
		if call.Name != "robot_status" || json.Unmarshal(call.Arguments, &a) != nil || a.Query != "chair" || len(base.calls) > 1 && a.Serial != "go2" {
			t.Fatalf("unexpected recall call: %+v", call)
		}
		return ToolResult{RobotSerial: "go2", Text: status}, nil
	}
	dir := t.TempDir()
	profile, err := ResolveProfile("general")
	if err != nil {
		t.Fatal(err)
	}
	engine, err := sessionEngine(&go2EvalScript{}, base, SessionOptions{Workspace: dir, MemoryDirectory: dir, Profile: profile, Device: "sim", NoMemory: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ prompt, want string }{
		{"How many chairs did you see last time?", "1 distinct chair"},
		{"Where did you last see them?", "2.0 m away at 90° right"},
	} {
		if err := engine.Turn(t.Context(), tc.prompt, nil, nil); err != nil {
			t.Fatal(err)
		}
		messages := engine.Messages()
		answer := messages[len(messages)-1].Content
		if !strings.Contains(answer, tc.want) || !strings.Contains(answer, "2026-11-01T12:30:00Z") {
			t.Fatal(answer)
		}
	}
	if len(base.calls) != 2 {
		t.Fatal(base.calls)
	}
}

func TestMapFreeRecallRequiresRobotScopedHistory(t *testing.T) {
	status := ToolResult{RobotSerial: "go2", Text: `{"survey_query":"chair","snapshot":{"Aligned":false},"last_session_survey":{"query":"chair","seen_at":"2026-11-01T12:30:00Z","visible":2,"resolved":false}}`}
	answer, err := recalledSurveyAnswer("chair", "go2", true, status)
	if err != nil || !strings.Contains(answer, "at least 2 chairs") || !strings.Contains(answer, "no room alignment") {
		t.Fatal(answer, err)
	}
	if _, err := recalledSurveyAnswer("chair", "other-robot", true, status); err == nil {
		t.Fatal("cross-robot recall")
	}
}

func TestSurveyReceiptsPreserveSingleFrameMinimum(t *testing.T) {
	result := ToolResult{RobotSerial: "go2", Text: `{"state":"completed","object_search":{"query":"chair","counts":[1,1,0,0,0,0],"turns":5,"survey":{"query":"chair","visible":1,"resolved":true,"seen_at":"2026-11-01T12:30:00Z"}}}`}
	answer, err := roomSurveyAnswer("chair", "go2", 3, result)
	if err != nil || !strings.Contains(answer, "single view was 3") {
		t.Fatal(answer, err)
	}
}

func TestChairQuestionsSelectIndividualOrSurveyMemory(t *testing.T) {
	memory := robotSessionMemory{target: "chair", serial: "go2"}
	for _, q := range []string{"Where did you last see them?", "Where did you last see the chairs?"} {
		survey := surveyQuestion(q, memory)
		if survey == nil || !survey.positions || survey.Query != "chair" || survey.Serial != "go2" {
			t.Errorf("%q: %+v", q, survey)
		}
	}
	for _, q := range []string{"Where did you last see the chair?", "Where did you last see it?"} {
		if surveyQuestion(q, memory) != nil || parseObjectRecall(q, memory) == nil {
			t.Errorf("expected individual sighting for %q", q)
		}
	}
}

func TestNamedSurveysAfterGatewayRestartWithoutRobot(t *testing.T) {
	dir := t.TempDir()
	store, err := twin.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rooms := []string{"Kitchen", "Office", "Studio", "Workshop", "Library", "Garage", "Hall", "Classroom", "Stockroom", "Lab"}
	start := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	for i, name := range rooms {
		room, err := store.Put(twin.Room{Site: twin.Site{Version: 1, ID: uuid.NewString(), Name: name, ModelRevision: uuid.NewString(), MetresPerModelUnit: 1}})
		if err != nil {
			t.Fatal(err)
		}
		s := chairsurvey.Result{Query: "chairs", Frame: room.Site.ID + "/" + room.Site.ModelRevision, SeenAt: start.Add(time.Duration(i) * time.Hour), Visible: i + 1, Resolved: i%2 == 0}
		if s.Resolved {
			for j := 0; j < s.Visible; j++ {
				s.Positions = append(s.Positions, chairsurvey.Point{X: float64(i + 1), Z: float64(j)})
			}
		}
		if err = store.SaveSurvey(s); err != nil {
			t.Fatal(err)
		}
	}
	store, err = twin.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	gateway := (&twin.Server{Store: store}).Handler()
	tool := Tool{Name: "robot_recall_object", Parameters: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"room":{"type":"string"},"serial":{"type":"string"},"survey":{"type":"boolean"}},"required":["query","survey"],"additionalProperties":false}`)}
	executor := &commandMetadataExecutor{engineTestExecutor: &engineTestExecutor{tools: []Tool{tool}}}
	executor.runResult = func(_ context.Context, c ToolCall) (ToolResult, error) {
		var q objectRecallQuestion
		if c.Name != tool.Name || json.Unmarshal(c.Arguments, &q) != nil || !q.Survey {
			t.Fatalf("unexpected lookup: %+v", c)
		}
		body, _ := json.Marshal(map[string]string{"action": "recall_survey", "query": q.Query, "destination": q.Room, "serial": "go2"})
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/robot/command", bytes.NewReader(body)))
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		return ToolResult{RobotSerial: "go2", Text: w.Body.String()}, nil
	}
	profile, err := ResolveProfile("general")
	if err != nil {
		t.Fatal(err)
	}
	engine, err := sessionEngine(&go2EvalScript{}, executor, SessionOptions{Profile: profile, Workspace: dir, MemoryDirectory: dir, Device: "sim", NoMemory: true})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(prompt string) string {
		t.Helper()
		if err := engine.Turn(t.Context(), prompt, nil, nil); err != nil {
			t.Fatal(prompt, err)
		}
		messages := engine.Messages()
		return messages[len(messages)-1].Content
	}
	for i, name := range rooms {
		count := ask(fmt.Sprintf("How many chairs did you see in the %s?", name))
		if !strings.Contains(count, fmt.Sprintf("in %s at %s", name, start.Add(time.Duration(i)*time.Hour).Format(time.RFC3339))) || !strings.Contains(count, surveyCountPhrase("chair", i+1, i%2 == 0)) {
			t.Fatal(count)
		}
		location := ask("Where did you last see them?")
		if i%2 != 0 {
			if !strings.Contains(location, "did not establish separate positions") {
				t.Fatal(location)
			}
			continue
		}
		for j := 0; j <= i; j++ {
			if !strings.Contains(location, fmt.Sprintf("x %.2f m, z %.2f m", float64(i+1), float64(j))) {
				t.Fatal(location)
			}
		}
	}
	if miss := ask("How many chairs did you see in the attic?"); !strings.Contains(miss, "no saved survey") {
		t.Fatal(miss)
	}
	if len(executor.calls) != 21 {
		t.Fatalf("unexpected number of lookups %d", len(executor.calls))
	}
}
