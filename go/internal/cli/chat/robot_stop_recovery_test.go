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
