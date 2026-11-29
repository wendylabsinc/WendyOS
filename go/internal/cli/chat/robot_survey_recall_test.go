package chat

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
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
		query, serial, positions, ok := surveyQuestion(q, memory)
		if !ok || !positions || query != "chair" || serial != "go2" {
			t.Errorf("%q: %q %q %v %v", q, query, serial, positions, ok)
		}
	}
	for _, q := range []string{"Where did you last see the chair?", "Where did you last see it?"} {
		if _, _, _, ok := surveyQuestion(q, memory); ok || parseObjectRecall(q, memory) == nil {
			t.Errorf("expected individual sighting for %q", q)
		}
	}
}
