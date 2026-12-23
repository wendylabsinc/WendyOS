package chat

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func navigationStatusTool() Tool {
	return Tool{Name: "robot_status", Parameters: json.RawMessage(`{"type":"object","properties":{"serial":{"type":"string"}},"additionalProperties":false}`)}
}

func TestRecognizedNavigationRespectsCurrentMapAndOwnership(t *testing.T) {
	for _, tc := range []struct{ name, status, answer string }{
		{"several rooms", `{"snapshot":{"Aligned":true},"destinations":{"Bedroom 1":{}},"recognized_places":{"bedroom 2":{}}}`, "Bedroom 1, bedroom 2"},
		{"ambiguous explicit names", `{"snapshot":{"Aligned":true},"destinations":{"Bedroom":{},"bedroom":{}}}`, "multiple destinations"},
		{"unknown destination", `{"snapshot":{"Aligned":true},"recognized_places":{"garden":{}}}`, "no destination"},
		{"requires localization", `{"snapshot":{"Aligned":false},"recognized_places":{"bedroom":{}}}`, ""},
		{"pending receipt", `{"snapshot":{"Aligned":true},"recognized_places":{"bedroom":{}},"pending_command_receipt":{"state":"running"}}`, ""},
		{"pending unknown", `{"snapshot":{"Aligned":true},"recognized_places":{"bedroom":{}},"pending_command_outcome":"unverified"}`, ""},
		{"lost telemetry", `{"snapshot":{"Disconnected":true,"Aligned":false,"ReadinessMessage":"Go2 odometry stream stopped delivering packets."}}`, "odometry stream stopped"},
		{"moving", `{"snapshot":{"Aligned":true,"Moving":true},"recognized_places":{"bedroom":{}}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotoCall, answer := namedPlaceNavigation("bedroom", ToolResult{Text: tc.status, RobotSerial: "robot-a"})
			if gotoCall != nil || (tc.answer == "" && answer != "") || !strings.Contains(answer, tc.answer) {
				t.Fatal(gotoCall, answer)
			}
		})
	}
}

func TestRecognizedNavigationHonorsDenialAndPriorInstructions(t *testing.T) {
	for _, restricted := range []bool{true, false} {
		base := &commandMetadataExecutor{engineTestExecutor: &engineTestExecutor{tools: []Tool{robotCommandTestTool(), navigationStatusTool()}}}
		base.runResult = func(_ context.Context, call ToolCall) (ToolResult, error) {
			if call.Name != "robot_status" || restricted {
				t.Fatal("unexpected dispatch", call, restricted)
			}
			return ToolResult{Text: `{"snapshot":{"Aligned":true},"recognized_places":{"garden":{}}}`, RobotSerial: "robot-a"}, nil
		}
		provider := engineTestProvider(func(context.Context, []Message, []Tool, func(string)) (Message, error) {
			if !restricted {
				t.Fatal("denied movement returned to model")
			}
			return Message{Content: "Holding position."}, nil
		})
		engine := NewEngine(provider, &robotCommandTools{base: base}, "")
		enableObjectWorkflow(engine)
		if restricted {
			engine.messages = append(engine.messages, Message{Role: "user", Content: "Do not move."})
		}
		approvals := 0
		if err := engine.Turn(context.Background(), "Go to the garden", nil, func(_ context.Context, call ToolCall) (bool, error) {
			if restricted || call.Name != "robot_command" || !strings.Contains(string(call.Arguments), `"serial":"robot-a"`) {
				t.Fatal(call)
			}
			approvals++
			return false, nil
		}); err != nil || (!restricted && (approvals != 1 || len(base.calls) != 1)) || (restricted && len(base.calls) != 0) {
			t.Fatal(err, approvals, base.calls)
		}
	}
}

func TestNavigationPreflightAllowsLocalizationBeforeOriginalDispatch(t *testing.T) {
	aligned := false
	base := &commandMetadataExecutor{engineTestExecutor: &engineTestExecutor{tools: []Tool{robotCommandTestTool(), navigationStatusTool()}}}
	base.runResult = func(_ context.Context, call ToolCall) (ToolResult, error) {
		if call.Name == "robot_status" {
			data, _ := json.Marshal(map[string]any{"snapshot": map[string]bool{"Aligned": aligned}})
			return ToolResult{Text: string(data), RobotSerial: "robot-a"}, nil
		}
		var args map[string]any
		_ = json.Unmarshal(call.Arguments, &args)
		if args["action"] == "localize_active" {
			aligned = true
			return ToolResult{Text: `{"state":"completed","snapshot":{"Aligned":true}}`, RobotSerial: "robot-a"}, nil
		}
		if !aligned || args["serial"] != "robot-a" {
			t.Fatal("unverified or unpinned navigation", args)
		}
		return ToolResult{Text: `{"state":"completed"}`, RobotSerial: "robot-a"}, nil
	}
	tools := &robotCommandTools{base: base}
	ctx := robotTurnContext()
	move := ToolCall{Name: "robot_command", Arguments: json.RawMessage(`{"action":"go_to","destination":"Desk"}`)}
	result, err := tools.ExecuteResult(ctx, move)
	if err == nil || !result.CommandNotStarted || !strings.Contains(err.Error(), "localize_active") || tools.pending != nil || len(base.calls) != 1 {
		t.Fatal("preflight dispatched movement or lost recovery", result, err, base.calls)
	}
	if _, err = tools.ExecuteResult(ctx, ToolCall{Name: "robot_command", Arguments: json.RawMessage(`{"action":"localize_active"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err = tools.ExecuteResult(ctx, move); err != nil {
		t.Fatal(err)
	}
	if _, err = tools.ExecuteResult(ctx, move); err != nil {
		t.Fatal(err)
	}
	if len(base.calls) != 4 {
		t.Fatal("completed movement replayed or re-preflighted", base.calls)
	}
	if commandIdentity(t, base.calls[1]) == commandIdentity(t, base.calls[3]) {
		t.Fatal("prerequisite reused movement identity")
	}
}

func TestNavigationPreflightFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		offered      bool
		serial       string
	}{
		{"unaligned", `{"snapshot":{"Aligned":false}}`, true, "robot-a"},
		{"invalid", `not json`, true, "robot-a"},
		{"missing", `{"snapshot":{}}`, true, "robot-a"},
		{"policy", `{"snapshot":{"Aligned":true}}`, false, "robot-a"},
		{"target changed", `{"snapshot":{"Aligned":true}}`, true, "robot-b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := &commandMetadataExecutor{engineTestExecutor: &engineTestExecutor{tools: []Tool{robotCommandTestTool()}}}
			if tc.offered {
				base.tools = append(base.tools, navigationStatusTool())
			}
			base.runResult = func(_ context.Context, call ToolCall) (ToolResult, error) {
				if call.Name != "robot_status" {
					t.Fatal("movement sent", call)
				}
				return ToolResult{Text: tc.status, RobotSerial: tc.serial}, nil
			}
			tools := &robotCommandTools{base: base}
			result, err := tools.ExecuteResult(robotTurnContext(), ToolCall{Name: "robot_command", Arguments: json.RawMessage(`{"action":"go_to","destination":"Desk","serial":"robot-a"}`)})
			if err == nil || !result.CommandNotStarted || tools.pending != nil {
				t.Fatal(result, err, tools.pending)
			}
		})
	}
}

func TestNavigationPreflightSkipsPendingReceipt(t *testing.T) {
	base := &engineTestExecutor{tools: []Tool{robotCommandTestTool(), navigationStatusTool()}}
	base.run = func(_ context.Context, call ToolCall) (string, error) {
		if len(base.calls) == 1 {
			if call.Name != "robot_status" {
				t.Fatal(call)
			}
			return `{"snapshot":{"Aligned":true}}`, nil
		}
		if call.Name != "robot_command" {
			t.Fatal("pending motion was preflighted", call)
		}
		if len(base.calls) == 2 {
			return `{"state":"running"}`, nil
		}
		if !strings.Contains(string(call.Arguments), `"receipt_only":true`) {
			t.Fatal("pending motion replayed", call)
		}
		return `{"state":"completed"}`, nil
	}
	tools := &robotCommandTools{base: base}
	move := ToolCall{Name: "robot_command", Arguments: json.RawMessage(`{"action":"go_to","destination":"Desk"}`)}
	if _, err := tools.ExecuteResult(robotTurnContext(), move); err != nil {
		t.Fatal(err)
	}
	if _, err := tools.ExecuteResult(robotTurnContext(), move); err != nil {
		t.Fatal(err)
	}
	if len(base.calls) != 3 {
		t.Fatal(base.calls)
	}
}

func TestNavigationStatusPrerequisiteIsConditional(t *testing.T) {
	for _, text := range []string{`{"snapshot":{"Aligned":true}}`, `{"snapshot":{}}`, `not json`} {
		result := navigationPrerequisiteEvidence(ToolResult{Text: text})
		if result.Text != text {
			t.Fatal("invented an alignment prerequisite", result)
		}
	}
	result := navigationPrerequisiteEvidence(ToolResult{Text: `{"snapshot":{"Aligned":false},"message":"not aligned"}`, RobotSerial: "robot-a"})
	for _, phrase := range []string{"localize_active", "required_before", "No motion for status-only, passive alignment or no-extra-motion requests", "pending movement receipt", "Failure, cancellation or unknown outcome blocks"} {
		if !strings.Contains(result.Text, phrase) {
			t.Fatal("missing conditional prerequisite", phrase, result)
		}
	}
	if result.RobotSerial != "robot-a" {
		t.Fatal("status target lost")
	}
}

func TestMoveAfterLocalizationUsesCurrentMapAndCamera(t *testing.T) {
	const serial = "go2-a"
	base := &commandMetadataExecutor{engineTestExecutor: &engineTestExecutor{tools: []Tool{robotCommandTestTool(), navigationStatusTool(), findObjectWorkflowTool()}}}
	base.runResult = func(_ context.Context, call ToolCall) (ToolResult, error) {
		var args struct {
			Serial, Action, Query string
			EvidenceID            string `json:"evidence_id"`
		}
		_ = json.Unmarshal(call.Arguments, &args)
		if args.Action == "localize_active" && len(base.calls) == 1 {
			return ToolResult{RobotSerial: serial, Text: `{"state":"completed","message":"Position confirmed.","snapshot":{"Aligned":true}}`}, nil
		}
		if args.Serial != serial {
			t.Fatalf("lost localized robot on %s: %s", call.Name, call.Arguments)
		}
		switch call.Name {
		case "robot_status":
			return ToolResult{RobotSerial: serial, Text: `{"snapshot":{"Aligned":true},"destinations":{}}`}, nil
		case "robot_find_object":
			if args.Query != "the brown chair" {
				t.Fatal(args)
			}
			result := navigableObjectResult(args.Query)
			result.RobotSerial = serial
			return result, nil
		case "robot_command":
			if args.Action == "go_to_object" && args.EvidenceID == "fresh-evidence" {
				return ToolResult{RobotSerial: serial, Text: `{"state":"completed","message":"Arrived."}`}, nil
			}
		}
		t.Fatalf("unexpected tool call %s %s", call.Name, call.Arguments)
		return ToolResult{}, nil
	}
	store := newTestMemoryStore(t)
	saveTestMemory(t, store, MemoryInput{Scope: "global", Kind: "preference", Title: "Short replies", Content: "Keep replies brief.", Evidence: "User preference."})
	provider := engineTestProvider(func(_ context.Context, _ []Message, _ []Tool, _ func(string)) (Message, error) {
		switch len(base.calls) {
		case 0:
			return Message{ToolCalls: []ToolCall{{Name: "robot_command", Arguments: json.RawMessage(`{"action":"localize_active"}`)}}}, nil
		case 2:
			return Message{ToolCalls: []ToolCall{{Name: "robot_find_object", Arguments: json.RawMessage(`{}`)}}}, nil
		case 3:
			return Message{ToolCalls: []ToolCall{{Name: "robot_command", Arguments: json.RawMessage(`{"action":"go_to_object"}`)}}}, nil
		default:
			t.Fatal("unexpected model decision", base.calls)
			return Message{}, nil
		}
	})
	engine := NewEngine(provider, NewMemoryTools(&robotCommandTools{base: base}, store), "")
	enableObjectWorkflow(engine)
	engine.SetMemoryEnabled(true)
	for _, tc := range []struct{ prompt, answer string }{
		{"Localize with motion in room 75F6FE5B-BCEC-4348-970B-6983905B1677", "Position confirmed."},
		{"Move to the kitchen", "no destination"},
		{"Move to the brown chair", "Arrived."},
	} {
		if err := engine.Turn(context.Background(), tc.prompt, nil, func(context.Context, ToolCall) (bool, error) { return true, nil }); err != nil {
			t.Fatal(err)
		}
		if got := engine.messages[len(engine.messages)-1].Content; !strings.Contains(got, tc.answer) {
			t.Fatalf("%s: %s", tc.prompt, got)
		}
	}
}

func TestPlaceLookupRetriesStatusOnceOnPreferredGateway(t *testing.T) {
	lookup := placeStatusLookup{serial: "go2-a", gateway: "gateway"}
	lookup.readStatus()
	disconnected := ToolResult{Text: "[NOT_CONNECTED] no device connected"}
	failed := errors.New("tool error")
	_, _, err := lookup.observe("kitchen", disconnected, failed)
	if err != nil || lookup.next == nil || lookup.next.Name != "device_connect" || string(lookup.next.Arguments) != `{"device":"gateway"}` {
		t.Fatal(lookup, err)
	}
	_, _, err = lookup.observe("kitchen", ToolResult{}, nil)
	if err != nil || lookup.next == nil || lookup.next.Name != "robot_status" || string(lookup.next.Arguments) != `{"serial":"go2-a"}` {
		t.Fatal(lookup, err)
	}
	if _, _, err = lookup.observe("kitchen", disconnected, failed); err == nil || lookup.next != nil {
		t.Fatal("repeated connection attempt", lookup, err)
	}
}
