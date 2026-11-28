package chat

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestSteppedTurnConfirmsEveryIncrement(t *testing.T) {
	for _, tc := range []struct {
		name, prompt string
		block, deny  int
		want         []int
		answer       string
	}{
		{"clear", "rotate 30 degrees at a time until 180", 0, 0, []int{30, 30, 30, 30, 30, 30}, "Completed the 180° turn in 6 steps"},
		{"blocked first", "rotate 30 degrees at a time until 180", 1, 0, []int{30}, "0° of 180° confirmed"},
		{"blocked later", "rotate 30 degrees at a time until 180", 3, 0, []int{30, 30, 30}, "60° of 180° confirmed"},
		{"approval declined", "rotate 30 degrees at a time until 180", 0, 2, []int{30}, "approval was declined"},
		{"right with remainder", "turn right 30 degrees at a time until 100", 0, 0, []int{-30, -30, -30, -10}, "Completed the 100° turn in 4 steps"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := &commandMetadataExecutor{engineTestExecutor: &engineTestExecutor{tools: []Tool{{Name: "robot_status"}, robotCommandTestTool()}}}
			var dispatched []int
			ids := map[string]bool{}
			base.runResult = func(_ context.Context, c ToolCall) (ToolResult, error) {
				if c.Name == "robot_status" {
					return ToolResult{Text: `{"snapshot":{"Ready":true}}`, RobotSerial: "go2"}, nil
				}
				var args struct {
					Degrees int
					Serial  string
					ID      string `json:"request_id"`
				}
				if err := json.Unmarshal(c.Arguments, &args); err != nil || args.Serial != "go2" || args.ID == "" || ids[args.ID] {
					t.Fatal("invalid or repeated command", c)
				}
				ids[args.ID] = true
				dispatched = append(dispatched, args.Degrees)
				result := `{"state":"completed","message":"Stop acknowledged."}`
				if len(dispatched) == tc.block {
					result = `{"state":"rejected","message":"An obstacle overlaps the turn."}`
				}
				return ToolResult{Text: result, RobotSerial: args.Serial}, nil
			}
			modelCalls := 0
			provider := engineTestProvider(func(context.Context, []Message, []Tool, func(string)) (Message, error) {
				modelCalls++
				if modelCalls > 1 {
					return Message{Content: "Completed 180 degrees."}, nil
				}
				return Message{ToolCalls: []ToolCall{{Name: "robot_command", Arguments: json.RawMessage(evalJSON(map[string]any{"action": "turn", "degrees": tc.want[0]}))}}}, nil
			})
			e := NewEngine(provider, &robotCommandTools{base: base}, "")
			e.robotControlMode = true
			approvals := 0
			err := e.Turn(context.Background(), tc.prompt, nil, func(context.Context, ToolCall) (bool, error) { approvals++; return approvals != tc.deny, nil })
			if err != nil || !slices.Equal(dispatched, tc.want) || modelCalls != 1 || !strings.Contains(e.messages[len(e.messages)-1].Content, tc.answer) {
				t.Fatalf("dispatch=%v final=%v err=%v", dispatched, e.messages[len(e.messages)-1], err)
			}
		})
	}
}
