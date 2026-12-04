package chat

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestReverseWalkPhrases(t *testing.T) {
	for text, want := range map[string]float64{
		"walk back 1m": 1, "walk back 1 meter": 1, "walk back 0.5m": .5,
		"walk back 0.5": .5, "walk forward -0.5m": .5, "walk forward −0.5m": .5,
		"walk 0.5 meters backward": .5, "move backwards 50 cm": .5, "please back up half a meter": .5,
	} {
		walk, answer := requestedWalk(text, nil)
		if answer != "" || walk == nil || walk.distance != want {
			t.Errorf("%q: %+v %q", text, walk, answer)
		}
	}
	for _, text := range []string{"walk forward 0.5m", "we should walk back soon", "walk back to the kitchen", "do not walk back 1m", "walk back 1m then turn", "1m"} {
		if walk, answer := requestedWalk(text, nil); walk != nil || answer != "" {
			t.Errorf("unexpected reverse intent %q", text)
		}
	}
}

func TestGuardedDirectWalkChat(t *testing.T) {
	for _, tc := range []struct {
		name, prompt, outcome string
		dispatches            int
	}{
		{"meter", "walk back 1 meter", "walked backward 1 m", 1},
		{"step right", "step 50cm to the right", "walked right 0.5 m", 1},
		{"review sidestep", "sidestep 50cm to the right", "Walk right rejected. Obstacle in the stopping area.", 1},
		{"step left", "sidestep left half a meter", "walked left 0.5 m", 1},
		{"negative forward", "walk forward -0.5m", "walked backward 0.5 m", 1},
		{"clarification", "walk back", "walked backward 0.5 m", 1},
		{"older tool schema", "walk back 0.5", "does not offer a backward walk", 0},
		{"older gateway", "walk back 0.5m", "Update the digital-twin app", 1},
		{"blocked floor", "walk back .5m", "rear floor is unobserved", 1},
		{"denied", "walk back .5m", "declined", 0},
		{"restricted", "walk back .5m", "remain stationary", 0},
		{"observations inactive", "walk back .5m", "walked backward 0.5 m", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			direction := "backward"
			switch tc.name {
			case "step right", "review sidestep":
				direction = "right"
			case "step left":
				direction = "left"
			}
			cmd := robotCommandTestTool()
			if tc.name != "older tool schema" {
				cmd.Parameters = json.RawMessage(strings.Replace(string(cmd.Parameters), `"forward"`, `"forward","backward","left","right"`, 1))
			}
			base := &commandMetadataExecutor{engineTestExecutor: &engineTestExecutor{tools: []Tool{cmd, {Name: "robot_status", Parameters: json.RawMessage(`{"type":"object"}`)}}}}
			dispatched := 0
			base.runResult = func(_ context.Context, call ToolCall) (ToolResult, error) {
				if call.Name == "robot_status" {
					if tc.name == "observations inactive" {
						return ToolResult{Text: "[INVALID_ARGUMENT] No robot observations are active.", RobotSerial: "go2"}, errors.New("MCP error")
					}
					return ToolResult{Text: `{"snapshot":{"Aligned":false}}`, RobotSerial: "go2"}, nil
				}
				var args struct {
					Action, Serial string
					Distance       float64 `json:"distance_meters"`
				}
				_ = json.Unmarshal(call.Arguments, &args)
				distance := .5
				if tc.name == "meter" {
					distance = 1
				}
				if call.Name != "robot_command" || args.Action != direction || args.Serial != "go2" || args.Distance != distance {
					t.Fatalf("wrong movement %s", call.Arguments)
				}
				dispatched++
				switch tc.name {
				case "older gateway":
					return ToolResult{Text: "[UNSUPPORTED] Update the digital-twin app on this gateway to use backward walking.", RobotSerial: "go2", CommandNotStarted: true}, errors.New("tool failed")
				case "blocked floor":
					return ToolResult{Text: `{"state":"rejected","message":"rear floor is unobserved"}`, RobotSerial: "go2"}, nil
				case "review sidestep":
					return ToolResult{Text: `{"state":"rejected","message":"Obstacle in the stopping area."}`, RobotSerial: "go2"}, nil
				default:
					return ToolResult{Text: `{"state":"completed"}`, RobotSerial: "go2"}, nil
				}
			}
			provider := engineTestProvider(func(_ context.Context, _ []Message, tools []Tool, _ func(string)) (Message, error) {
				if tc.name != "restricted" && tc.name != "review sidestep" {
					t.Fatal("unexpected model round")
				}
				if len(tools) != 1 || tools[0].Name != "robot_command" || !strings.Contains(string(tools[0].Parameters), `"`+direction+`"`) {
					t.Fatal("missing bound walk", tools)
				}
				if tc.name == "review sidestep" {
					for _, fact := range []string{"robot_status identified Go2 go2", "0.5 m walk right", "without map alignment", "stopping room"} {
						if !strings.Contains(tools[0].Description, fact) {
							t.Fatalf("walk description omitted %q", fact)
						}
					}
					return Message{ToolCalls: []ToolCall{{Name: "robot_command", Arguments: json.RawMessage(`{"action":"right"}`)}}}, nil
				}
				return Message{Content: "Go2 will remain stationary."}, nil
			})
			e := NewEngine(provider, &robotCommandTools{base: base}, "")
			e.robotControlMode, e.allowAutomaticObjectSearch = true, true
			if tc.name == "review sidestep" {
				// Custom instructions require a model decision after robot_status.
				e.allowAutomaticObjectSearch = false
			}
			if tc.name == "restricted" {
				e.messages = append(e.messages, Message{Role: "user", Content: "Stay still."})
			}
			approve := func(_ context.Context, call ToolCall) (bool, error) {
				if call.Name != "robot_command" || !strings.Contains(string(call.Arguments), `"`+direction+`"`) {
					t.Fatalf("incorrect approval %s", call.Arguments)
				}
				return tc.name != "denied", nil
			}
			ctx := context.Background()
			if err := e.Turn(ctx, tc.prompt, nil, approve); err != nil {
				t.Fatal(err)
			}
			if tc.name == "clarification" {
				if len(base.calls) != 0 {
					t.Fatal("called robot before distance known")
				}
				if err := e.Turn(ctx, "0.5m", nil, approve); err != nil {
					t.Fatal(err)
				}
			}
			messages := e.Messages()
			if got := messages[len(messages)-1].Content; !strings.Contains(got, tc.outcome) || dispatched != tc.dispatches {
				t.Fatalf("reply %q, dispatches %d", got, dispatched)
			}
			for _, followup := range []string{"1m", "1 meter"} {
				before := len(base.calls)
				if err := e.Turn(ctx, followup, nil, approve); err != nil {
					t.Fatal(err)
				}
				if before != len(base.calls) {
					t.Fatal("bare distance replayed motion")
				}
			}
		})
	}
}
