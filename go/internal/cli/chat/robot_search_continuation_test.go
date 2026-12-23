package chat

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestAdvisedCameraMiss(t *testing.T) {
	const target = "pelican case"
	for _, action := range []string{"promise", "unrelated command", "repeated promise"} {
		t.Run(action, func(t *testing.T) {
			base := &commandMetadataExecutor{engineTestExecutor: &engineTestExecutor{tools: []Tool{findObjectWorkflowTool(), robotCommandTestTool()}}}
			base.runResult = func(_ context.Context, call ToolCall) (ToolResult, error) {
				if call.Name == "robot_find_object" {
					return missedObjectResult(target), nil
				}
				var args struct{ Action, Serial, Query, Model string }
				_ = json.Unmarshal(call.Arguments, &args)
				if args.Action != "find_active" || args.Serial != "robot-a" || args.Query != target || args.Model != "vision-a" {
					t.Fatalf("unrelated physical command dispatched: %s", call.Arguments)
				}
				return ToolResult{Text: `{"state":"failed","message":"No safe next view."}`, RobotSerial: "robot-a"}, nil
			}
			rounds := 0
			promise := "No match found in the current image. Let me attempt to localize the Go2 to improve accuracy."
			provider := engineTestProvider(func(_ context.Context, messages []Message, _ []Tool, stream func(string)) (Message, error) {
				rounds++
				if rounds == 1 {
					return Message{ToolCalls: []ToolCall{{Name: "robot_find_object", Arguments: json.RawMessage(`{"query":"pelican case"}`)}}}, nil
				}
				if !strings.Contains(messages[len(messages)-1].Content, "find_active") {
					t.Fatal("no bound continuation after confirmed camera miss")
				}
				if rounds == 2 || action == "repeated promise" {
					if action == "unrelated command" {
						return Message{ToolCalls: []ToolCall{{Name: "robot_command", Arguments: json.RawMessage(`{"action":"localize_active","serial":"robot-a"}`)}}}, nil
					}
					stream(promise)
					return Message{Content: promise}, nil
				}
				return Message{ToolCalls: []ToolCall{{Name: "robot_command", Arguments: json.RawMessage(`{"action":"find_active","serial":"robot-a","model":"vision-a","query":"pelican case"}`)}}}, nil
			})
			store := newTestMemoryStore(t)
			saveTestMemory(t, store, MemoryInput{Scope: "device", Device: "go2", Kind: "preference", Title: "Search replies", Content: "Keep search replies brief.", Evidence: "The user requested this."})
			engine := NewEngine(provider, NewMemoryTools(&robotCommandTools{base: base}, store), "")
			enableObjectWorkflow(engine)
			engine.SetMemoryEnabled(true)
			var visible strings.Builder
			err := engine.Turn(context.Background(), "Find a pelican case", func(event Event) {
				if event.Type == "text" {
					visible.WriteString(event.Text)
				}
			}, func(context.Context, ToolCall) (bool, error) { return true, nil })
			if rounds != 3 || strings.Contains(visible.String(), promise) {
				t.Fatalf("rounds=%d, published %q", rounds, visible.String())
			}
			for _, message := range engine.Messages() {
				if message.Role == "assistant" && strings.Contains(message.Content, promise) {
					t.Fatal("recorded an unstarted localization in chat history")
				}
			}
			if action == "repeated promise" {
				if err == nil || len(base.calls) != 1 {
					t.Fatalf("reported a search after camera only: %v", err)
				}
			} else if err != nil || len(base.calls) != 2 || !strings.Contains(visible.String(), "No safe next view.") {
				t.Fatalf("calls=%v, answer=%q, err=%v", base.calls, visible.String(), err)
			}
		})
	}
}

func TestFindAfterConnectionReportsCameraFailureWithoutLocalization(t *testing.T) {
	base := &commandMetadataExecutor{engineTestExecutor: &engineTestExecutor{tools: []Tool{findObjectWorkflowTool(), robotCommandTestTool()}}}
	base.runResult = func(context.Context, ToolCall) (ToolResult, error) {
		return ToolResult{}, errors.New("rpc error: code = Unavailable")
	}
	engine := NewEngine(engineTestProvider(func(context.Context, []Message, []Tool, func(string)) (Message, error) {
		t.Fatal("model was asked to recover a camera failure by selecting another command")
		return Message{}, nil
	}), &robotCommandTools{base: base}, "")
	enableObjectWorkflow(engine)
	engine.messages = append(engine.messages, Message{Role: "user", Content: "connect it"}, Message{Role: "assistant", Content: "Connected."})
	if err := engine.Turn(context.Background(), "Do it, find the door", nil, func(context.Context, ToolCall) (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	if len(base.calls) != 1 || base.calls[0].Name != "robot_find_object" || !strings.Contains(engine.messages[len(engine.messages)-1].Content, "Unavailable") {
		t.Fatal(base.calls, engine.messages[len(engine.messages)-1])
	}
}

func TestPronounSearchReportsExecutedTargetAndTerminalReason(t *testing.T) {
	base := &engineTestExecutor{tools: []Tool{robotCommandTestTool()}, run: func(context.Context, ToolCall) (string, error) {
		return `{"state":"failed","message":"No observed floor for another view."}`, nil
	}}
	rounds := 0
	engine := NewEngine(engineTestProvider(func(context.Context, []Message, []Tool, func(string)) (Message, error) {
		rounds++
		if rounds > 1 {
			t.Fatal("model asked to invent a follow-up after the terminal search")
		}
		return Message{ToolCalls: []ToolCall{{Name: "robot_command", Arguments: json.RawMessage(`{"action":"find_active","serial":"robot-a","query":"pelican case"}`)}}}, nil
	}), &robotCommandTools{base: base}, "")
	if err := engine.Turn(context.Background(), "search for it", nil, func(context.Context, ToolCall) (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	if got := engine.messages[len(engine.messages)-1].Content; !strings.Contains(got, "pelican case") || !strings.Contains(got, "No observed floor") {
		t.Fatal(got)
	}
}

func TestCameraSearchRejectsAlignmentAndRetainsStop(t *testing.T) {
	f := &robotFindWorkflow{}
	f.queue("robot_command", map[string]string{"action": "find_active", "serial": "robot-a", "query": "chair"})
	other := ToolCall{Name: "robot_command", Arguments: json.RawMessage(`{"action":"localize_active","serial":"robot-a"}`)}
	stop := ToolCall{ID: "stop", Name: "robot_command", Arguments: json.RawMessage(`{"action":"stop"}`)}
	msg := Message{ToolCalls: []ToolCall{other}}
	if !rejectSearchLocalization(&msg) {
		t.Fatal("search accepted unnecessary localization")
	}
	msg.ToolCalls = append(msg.ToolCalls, stop)
	if rejectSearchLocalization(&msg) || len(msg.ToolCalls) != 1 || msg.ToolCalls[0].ID != stop.ID {
		t.Fatal("the unrelated command prevented Stop", msg.ToolCalls)
	}
	msg.ToolCalls = []ToolCall{*f.queued}
	if rejectSearchLocalization(&msg) {
		t.Fatal("rejected the requested search")
	}
}

func TestPlainSearchUsesLocalViewpointsWithAnAvailableRoom(t *testing.T) {
	for _, tc := range []struct{ prompt, query string }{
		{"Do it, find the door", "the door"},
		{"Search for a blue chair in the room", "a blue chair"},
		{"Find a pelican case", "a pelican case"},
	} {
		t.Run(tc.prompt, func(t *testing.T) {
			base := &commandMetadataExecutor{engineTestExecutor: &engineTestExecutor{tools: []Tool{findObjectWorkflowTool(), robotCommandTestTool()}}}
			base.runResult = func(_ context.Context, call ToolCall) (ToolResult, error) {
				var args struct{ Action, Query, Model, Serial string }
				_ = json.Unmarshal(call.Arguments, &args)
				if call.Name == "robot_find_object" && len(base.calls) == 1 && args.Query == tc.query {
					return localizableObjectMiss(args.Query), nil
				}
				if len(base.calls) != 2 || args.Action != "find_active" || args.Query != tc.query || args.Serial != "robot-a" || args.Model != "vision-a" {
					t.Fatal("plain find started an unrelated command", call)
				}
				return ToolResult{Text: `{"state":"failed","message":"No safe next view."}`, RobotSerial: "robot-a"}, nil
			}
			engine := NewEngine(engineTestProvider(func(context.Context, []Message, []Tool, func(string)) (Message, error) {
				t.Fatal("simple search returned to the model after a terminal failure")
				return Message{}, nil
			}), &robotCommandTools{base: base}, "")
			enableObjectWorkflow(engine)
			if err := engine.Turn(context.Background(), tc.prompt, nil, func(context.Context, ToolCall) (bool, error) { return true, nil }); err != nil {
				t.Fatal(err)
			}
			if len(base.calls) != 2 {
				t.Fatal(base.calls)
			}
		})
	}
}

func TestCameraMissGrantsNoSearchAuthority(t *testing.T) {
	for _, prompt := range []string{"Find the tool caddy", "Find a pelican case in this image", "Find a case if safe"} {
		t.Run(prompt, func(t *testing.T) {
			base := &commandMetadataExecutor{engineTestExecutor: &engineTestExecutor{tools: []Tool{findObjectWorkflowTool(), robotCommandTestTool()}}}
			base.runResult = func(context.Context, ToolCall) (ToolResult, error) { return missedObjectResult("tool caddy"), nil }
			rounds := 0
			engine := NewEngine(engineTestProvider(func(_ context.Context, messages []Message, _ []Tool, stream func(string)) (Message, error) {
				rounds++
				if rounds == 1 {
					return Message{ToolCalls: []ToolCall{{Name: "robot_find_object", Arguments: json.RawMessage(`{"query":"tool caddy"}`)}}}, nil
				}
				if messages[len(messages)-1].Role == "system" || rounds > 2 {
					t.Fatal("a camera lookup created movement advice")
				}
				stream("Let me attempt a passive localization to improve accuracy.")
				return Message{}, nil
			}), &robotCommandTools{base: base}, "")
			enableObjectWorkflow(engine)
			var shown strings.Builder
			if err := engine.Turn(context.Background(), prompt, func(e Event) {
				if e.Type == "text" {
					shown.WriteString(e.Text)
				}
			}, func(context.Context, ToolCall) (bool, error) { return true, nil }); err != nil {
				t.Fatal(err)
			}
			if len(base.calls) != 1 || shown.String() != `The Go2 camera did not see "tool caddy" in the current view.` {
				t.Fatal(base.calls, shown.String())
			}
		})
	}
}
