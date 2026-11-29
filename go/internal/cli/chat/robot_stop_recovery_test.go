package chat

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestChatStopRecovery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		actions string
	}{
		{"acknowledged", "connect stop"},
		{"connection failed", "connect"},
		{"different robot", "connect"},
		{"stop failed", "connect stop"},
		{"stop declined", "connect"},
		{"unknown target", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := &commandMetadataExecutor{engineTestExecutor: &engineTestExecutor{tools: []Tool{robotCommandTestTool()}}}
			serial := "go2-a"
			if tc.name == "unknown target" {
				serial = ""
			}
			var actions []string
			var e *Engine
			var original *robotCommandAttempt
			base.runResult = func(_ context.Context, call ToolCall) (ToolResult, error) {
				var args struct {
					Action, Serial string
					ReceiptOnly    bool `json:"receipt_only"`
				}
				if err := json.Unmarshal(call.Arguments, &args); err != nil {
					t.Fatal(err)
				}
				if len(base.calls) == 1 && args.Action == "localize_active" {
					original = e.robotCommands.pending.attempt
					return ToolResult{Text: `{"state":"running"}`, RobotSerial: serial}, nil
				}
				if args.ReceiptOnly && args.Action == "localize_active" && commandIdentity(t, call) == commandIdentity(t, base.calls[0]) {
					return ToolResult{Text: `{"state":"unknown"}`, RobotSerial: serial}, nil
				}
				actions = append(actions, args.Action)
				if args.Serial != "go2-a" || args.ReceiptOnly {
					t.Fatalf("unexpected recovery arguments %s", call.Arguments)
				}
				switch {
				case tc.name == "connection failed" && args.Action == "connect", tc.name == "stop failed" && args.Action == "stop":
					return ToolResult{Text: `{"state":"failed","message":"offline"}`, RobotSerial: serial}, nil
				case tc.name == "different robot":
					return ToolResult{Text: `{"state":"completed"}`, RobotSerial: "go2-b"}, nil
				}
				return ToolResult{Text: `{"state":"completed"}`, RobotSerial: serial}, nil
			}
			modelCalls := 0
			provider := engineTestProvider(func(context.Context, []Message, []Tool, func(string)) (Message, error) {
				modelCalls++
				return Message{ToolCalls: []ToolCall{{Name: "robot_command", Arguments: json.RawMessage(`{"action":"localize_active"}`)}}}, nil
			})
			profile, _ := ResolveProfile("device-control")
			dir := t.TempDir()
			var err error
			e, err = sessionEngine(provider, base, SessionOptions{Profile: profile, Config: Config{Provider: "ollama"}, Workspace: dir, MemoryDirectory: dir, NoMemory: true})
			if err != nil {
				t.Fatal(err)
			}
			e.robotCommands.followInterval = time.Millisecond
			var approvals []string
			approve := func(_ context.Context, call ToolCall) (bool, error) {
				var args struct{ Action string }
				_ = json.Unmarshal(call.Arguments, &args)
				approvals = append(approvals, args.Action)
				return !(tc.name == "stop declined" && args.Action == "stop"), nil
			}
			ctx := context.Background()
			err = e.Turn(ctx, "Localize with motion", nil, approve)
			if got := strings.Join(actions, " "); got != tc.actions || modelCalls != 1 {
				t.Fatalf("recovery actions %q, model calls %d", got, modelCalls)
			}
			wantApprovals := tc.actions
			if tc.name == "stop declined" {
				wantApprovals = "connect stop"
			}
			wantApprovals = strings.TrimSpace("localize_active " + wantApprovals)
			if strings.Join(approvals, " ") != wantApprovals {
				t.Fatalf("approvals: %v", approvals)
			}
			if len(base.calls) != 2+len(actions) {
				t.Fatal("movement was dispatched or polled again during recovery")
			}
			ok := tc.name == "acknowledged"
			history := e.Messages()
			answer := history[len(history)-1].Content
			if (e.robotCommands.pending == nil) != ok || original.completed || original.stopped != ok {
				t.Fatal("recovery incorrectly reconciled original motion")
			}
			if ok && (err != nil || !strings.Contains(answer, "acknowledged Stop")) {
				t.Fatalf("missing acknowledgement: %q %v", answer, err)
			}
			if !ok && err == nil && !strings.Contains(answer, "unconfirmed") {
				t.Fatalf("missing failure: %q", answer)
			}
		})
	}
}

// The first localization lost its receipt after a transient status failure.
// A second, explicitly requested search finished but could not establish a pose.
func TestLocalizationRetryAfterAcknowledgedStop(t *testing.T) {
	const exhausted = "Position search exhausted its available viewpoints without confirming alignment. Several room positions still fit. Latest rejection: Discovery stopped after turning: insufficient stopping room near the waypoint. Last look turn requested +60° at +1.0 rad/s, odometry +61°."
	steps := []struct {
		action, state string
		lookup        bool
	}{
		{"localize_active", "running", false},
		{"localize_active", "timeout", true},
		{"localize_active", "unknown", true},
		{"connect", "completed", false},
		{"stop", "completed", false},
		{"localize_active", "running", false},
		{"localize_active", "failed", true},
	}
	base := &commandMetadataExecutor{engineTestExecutor: &engineTestExecutor{tools: []Tool{robotCommandTestTool()}}}
	var lastSearchID string
	base.runResult = func(_ context.Context, call ToolCall) (ToolResult, error) {
		i := len(base.calls) - 1
		if i >= len(steps) {
			t.Fatalf("unexpected extra call %s", call.Arguments)
		}
		step := steps[i]
		var args struct {
			Action, Serial string
			Lookup         bool `json:"receipt_only"`
		}
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			t.Fatal(err)
		}
		if args.Action != step.action || args.Lookup != step.lookup {
			t.Fatalf("step %d got %s, want %+v", i, call.Arguments, step)
		}
		if (args.Lookup || args.Action == "connect" || args.Action == "stop") && args.Serial != "go2-a" {
			t.Fatalf("step %d lost the original robot: %s", i, call.Arguments)
		}
		id := commandIdentity(t, call)
		if args.Lookup && id != lastSearchID {
			t.Fatal("polled a different search")
		}
		if !args.Lookup && args.Action == "localize_active" {
			if id == lastSearchID {
				t.Fatal("new search reused old receipt")
			}
			lastSearchID = id
		}
		if step.state == "timeout" {
			return ToolResult{}, context.DeadlineExceeded
		}
		result := robotReceipt{State: step.state}
		if step.state == "failed" {
			result.Message = exhausted
		}
		raw, err := json.Marshal(struct {
			robotReceipt
			Snapshot struct{ Aligned bool } `json:"snapshot"`
		}{robotReceipt: result})
		if err != nil {
			t.Fatal(err)
		}
		return ToolResult{Text: string(raw), RobotSerial: "go2-a"}, nil
	}
	provider := engineTestProvider(func(context.Context, []Message, []Tool, func(string)) (Message, error) {
		return Message{ToolCalls: []ToolCall{{Name: "robot_command", Arguments: json.RawMessage(`{"action":"localize_active"}`)}}}, nil
	})
	profile, _ := ResolveProfile("device-control")
	dir := t.TempDir()
	e, err := sessionEngine(provider, base, SessionOptions{Profile: profile, Config: Config{Provider: "ollama"}, Workspace: dir, MemoryDirectory: dir, NoMemory: true})
	if err != nil {
		t.Fatal(err)
	}
	e.robotCommands.followInterval = time.Millisecond
	var approvals []string
	approve := func(_ context.Context, call ToolCall) (bool, error) {
		var args struct{ Action string }
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			t.Fatal(err)
		}
		approvals = append(approvals, args.Action)
		return true, nil
	}
	for _, turn := range []struct {
		calls           int
		reply, approved string
	}{
		{5, "acknowledged Stop", "localize_active connect stop"},
		{7, "I don't know where I am", "localize_active connect stop localize_active"},
	} {
		if err := e.Turn(t.Context(), "Localize with motion", nil, approve); err != nil {
			t.Fatal(err)
		}
		messages := e.Messages()
		answer := messages[len(messages)-1].Content
		if len(base.calls) != turn.calls || strings.Join(approvals, " ") != turn.approved || !strings.Contains(answer, turn.reply) {
			t.Fatalf("after %d calls, approvals %v, reply %q", len(base.calls), approvals, answer)
		}
	}
}
