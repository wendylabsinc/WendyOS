package chat

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestRobotTaskBoundaryClearsModelEvidence(t *testing.T) {
	executor := &engineTestExecutor{tools: []Tool{{Name: "inspect"}}, run: func(context.Context, ToolCall) (string, error) { return "old frame", nil }}
	rounds := 0
	provider := engineTestProvider(func(_ context.Context, messages []Message, _ []Tool, _ func(string)) (Message, error) {
		rounds++
		switch rounds {
		case 1:
			return Message{ToolCalls: []ToolCall{{Name: "inspect", Arguments: json.RawMessage(`{}`)}}}, nil
		case 2:
			if messages[len(messages)-1].Content != "old frame" {
				t.Fatal("dropped evidence within task")
			}
			return Message{Content: "old conclusion"}, nil
		default:
			raw, _ := json.Marshal(messages)
			for _, stale := range []string{"old conclusion", "old frame", "ToolCallID\":\"wendy_call"} {
				if strings.Contains(string(raw), stale) {
					t.Fatalf("previous physical evidence replayed: %s", raw)
				}
			}
			if !strings.Contains(string(raw), "Never move without permission") || messages[len(messages)-1].Content != "What can you check?" {
				t.Fatalf("lost operator constraint: %s", raw)
			}
			return Message{Content: "Ready."}, nil
		}
	})
	e := NewEngine(provider, executor, "robot instructions")
	e.robotControlMode = true
	for _, prompt := range []string{"Never move without permission.", "What can you check?"} {
		if err := e.Turn(t.Context(), prompt, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if rounds != 3 || len(e.Messages()) != 7 {
		t.Fatal("missing transcript", rounds, e.Messages())
	}
	e.Reset()
	if len(e.robotSession.restrictions) != 0 || e.robotSession.target != "" {
		t.Fatal("reset retained robot session")
	}
}
