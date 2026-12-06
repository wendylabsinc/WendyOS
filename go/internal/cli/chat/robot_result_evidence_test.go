package chat

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestStandaloneAlignmentWaitsForModelToolCall(t *testing.T) {
	const refusal = "I can't perform that action."
	const outcome = "Alignment confirmed."
	for _, tc := range []struct {
		prompt, action, announcement string
	}{
		{"localize with motion", "localize_active", "Requesting localization with motion."},
		{"align without moving", "localize", "Requesting localization without moving."},
		{"align", "", refusal},
	} {
		t.Run(tc.prompt, func(t *testing.T) {
			base := &engineTestExecutor{tools: []Tool{robotCommandTestTool()}}
			base.run = func(context.Context, ToolCall) (string, error) {
				if tc.action == "localize_active" && len(base.calls) == 1 {
					return `{"state":"running","message":"Matching current observations."}`, nil
				}
				return `{"state":"completed","message":"Alignment confirmed.","snapshot":{"Aligned":true}}`, nil
			}
			provider := engineTestProvider(func(_ context.Context, _ []Message, _ []Tool, emit func(string)) (Message, error) {
				emit(refusal)
				var reply Message
				if tc.action != "" {
					reply.ToolCalls = []ToolCall{{Name: "robot_command", Arguments: json.RawMessage(`{"action":"` + tc.action + `"}`)}}
				}
				return reply, nil
			})
			engine := NewEngine(provider, &robotCommandTools{base: base, followInterval: time.Millisecond}, "")
			engine.robotControlMode = true
			var visible []string
			err := engine.Turn(context.Background(), tc.prompt, func(event Event) {
				switch event.Type {
				case "text":
					visible = append(visible, event.Text)
				case "tool_progress":
					visible = append(visible, "progress")
				}
			}, func(context.Context, ToolCall) (bool, error) {
				visible = append(visible, "approval")
				return true, nil
			})
			want := []string{tc.announcement}
			if tc.action != "" {
				want = append(want, "approval")
				if tc.action == "localize_active" {
					want = append(want, "progress")
				}
				want = append(want, outcome)
			}
			if err != nil || !slices.Equal(visible, want) || engine.Messages()[1].Content != tc.announcement {
				t.Fatalf("visible %q, history %v, error %v", visible, engine.Messages(), err)
			}
		})
	}
}

const staleFaultReceipt = `{"state":"failed","message":"No unique room match after the bounded search.","snapshot":{"MeasurementsReady":true,"ReadinessMessage":"Fresh Go2 odometry and LiDAR measurements.","PoseReceivedAgeMS":42,"LatestObservationFault":{"at":"2026-11-26T18:02:10Z","error":"LiDAR needs fresh odometry","poseAgeMS":null},"LastMotionFailure":"Earlier turn blocked","Message":"Earlier operation failed","ScanReceivedUnixNanos":1795717000123456789,"Aligned":false}}`

func TestRobotResultSeparatesOutcomeReadinessAndHistory(t *testing.T) {
	for _, action := range []string{"connect", "localize", "localize_active", "turn", "forward", "stop", "go_to", "remember", "go_to_object"} {
		t.Run(action, func(t *testing.T) {
			got, notice := robotResultEvidence(ToolCall{Name: "robot_command", Arguments: json.RawMessage(`{"action":"` + action + `"}`)}, staleFaultReceipt)
			if notice != "failed: No unique room match after the bounded search." {
				t.Fatalf("terminal outcome changed: %q", notice)
			}
			var evidence struct {
				Outcome robotReceipt                                  `json:"command_outcome"`
				Current map[string]json.RawMessage                    `json:"current_observation_readiness"`
				Other   struct{ Snapshot map[string]json.RawMessage } `json:"controller_result"`
				History map[string]json.RawMessage                    `json:"historical_diagnostics"`
			}
			if err := json.Unmarshal([]byte(got), &evidence); err != nil {
				t.Fatal(err)
			}
			if evidence.Outcome.State != "failed" || evidence.Outcome.Message != "No unique room match after the bounded search." || string(evidence.Current["MeasurementsReady"]) != "true" {
				t.Fatal("outcome or current readiness changed")
			}
			if string(evidence.Other.Snapshot["ScanReceivedUnixNanos"]) != "1795717000123456789" {
				t.Fatal("timestamp precision lost")
			}
			if len(evidence.History) != 3 || evidence.Other.Snapshot["LatestObservationFault"] != nil || evidence.Other.Snapshot["ReadinessMessage"] != nil {
				t.Fatal("history or readiness duplicated in current snapshot")
			}
			var source struct{ Snapshot map[string]json.RawMessage }
			_ = json.Unmarshal([]byte(staleFaultReceipt), &source)
			for _, key := range robotHistoricalFields {
				if string(source.Snapshot[key]) != string(evidence.History["snapshot."+key]) {
					t.Fatalf("diagnostic %s changed", key)
				}
			}
			if strings.Count(got, "LiDAR needs fresh odometry") != 1 || !strings.Contains(got, "do not establish this command's cause") {
				t.Fatal("historical cause not labeled or duplicated")
			}
		})
	}
}

func TestRobotStatusPreservesTrackedReceiptWithoutInventingOutcome(t *testing.T) {
	raw := `{"snapshot":{"Ready":true,"Message":"Legacy","LatestObservationFault":null},"pending_command_receipt":` + staleFaultReceipt + `,"destinations":["Kitchen"]}`
	got, notice := robotResultEvidence(ToolCall{Name: "robot_status"}, raw)
	var evidence map[string]json.RawMessage
	if err := json.Unmarshal([]byte(got), &evidence); err != nil {
		t.Fatal(err)
	}
	if notice != "" || evidence["command_outcome"] != nil || evidence["tracked_command_outcome"] == nil {
		t.Fatal("status invented a new command outcome")
	}
	var other struct {
		Pending      struct{ Snapshot map[string]json.RawMessage } `json:"pending_command_receipt"`
		Destinations []string
	}
	_ = json.Unmarshal(evidence["controller_result"], &other)
	if string(other.Pending.Snapshot["MeasurementsReady"]) != "true" || other.Pending.Snapshot["LatestObservationFault"] != nil || len(other.Destinations) != 1 {
		t.Fatal("tracked snapshot or destinations lost")
	}
	for _, raw := range []string{`{"snapshot":{"Ready":false}}`, `{"state":"unexpected","message":"unknown format"}`, "Tool error: unavailable"} {
		_, notice := robotResultEvidence(ToolCall{Name: "robot_status"}, raw)
		if notice != "" {
			t.Fatal("status produced terminal notice")
		}
	}
	unchanged, notice := robotResultEvidence(ToolCall{Name: "wendy_status"}, staleFaultReceipt)
	if unchanged != staleFaultReceipt || notice != "" {
		t.Fatal("unrelated tool result changed")
	}
}

func TestRobotTerminalNoticePrecedesModelAndRawToolResultStaysIntact(t *testing.T) {
	for _, state := range []string{"completed", "failed", "rejected", "canceled", "superseded", "running", "unknown"} {
		t.Run(state, func(t *testing.T) {
			raw := strings.Replace(staleFaultReceipt, `"state":"failed"`, `"state":"`+state+`"`, 1)
			base := &engineTestExecutor{tools: []Tool{{Name: "robot_command", Parameters: json.RawMessage(`{"type":"object"}`)}}}
			base.run = func(context.Context, ToolCall) (string, error) { return raw, nil }
			var events []Event
			round := 0
			provider := engineTestProvider(func(_ context.Context, messages []Message, _ []Tool, _ func(string)) (Message, error) {
				round++
				if round == 1 {
					return Message{ToolCalls: []ToolCall{{ID: "command", Name: "robot_command", Arguments: json.RawMessage(`{"action":"localize"}`)}}}, nil
				}
				if !strings.HasPrefix(messages[len(messages)-1].Content, `{"command_outcome":`) {
					t.Fatal("model did not receive outcome first")
				}
				terminal := state != "running" && state != "unknown"
				found := false
				for _, e := range events {
					if e.Type == "robot_outcome" {
						found = true
						if e.Text != state+": No unique room match after the bounded search." {
							t.Fatal("outcome paraphrased")
						}
					}
				}
				if found != terminal {
					t.Fatal("visible terminal outcome missing or running misreported")
				}
				return Message{Content: "Result received."}, nil
			})
			e := NewEngine(provider, base, "")
			if err := e.Turn(context.Background(), "Align without moving", func(event Event) { events = append(events, event) }, nil); err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				if event.Type == "tool_result" && event.Text != raw {
					t.Fatal("raw tool transcript changed")
				}
			}
		})
	}
	m := newChatModel(context.Background(), UIOptions{})
	m.handleEvent(Event{Type: "robot_outcome", Text: "failed: Exact controller reason"})
	last := m.transcript[len(m.transcript)-1]
	if isActivityEntry(last) || last.title != "Robot outcome" || last.text != "failed: Exact controller reason" {
		t.Fatal("terminal notice hidden in collapsed tools")
	}
}

func TestRobotTerminalOutcomeSurvivesLargeSnapshot(t *testing.T) {
	raw := `{"snapshot":{"large_diagnostic":"` + strings.Repeat("x", maxToolOutputBytes) + `"},"state":"failed","message":"No unique match."}`
	base := &engineTestExecutor{tools: []Tool{{Name: "robot_command", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	base.run = func(context.Context, ToolCall) (string, error) { return raw, nil }
	notice := ""
	round := 0
	provider := engineTestProvider(func(_ context.Context, messages []Message, _ []Tool, _ func(string)) (Message, error) {
		round++
		if round == 1 {
			return Message{ToolCalls: []ToolCall{{ID: "command", Name: "robot_command", Arguments: json.RawMessage(`{"action":"localize"}`)}}}, nil
		}
		if notice != "failed: No unique match." || !strings.HasPrefix(messages[len(messages)-1].Content, `{"command_outcome":{"message":"No unique match.","state":"failed"}`) {
			t.Fatal("large snapshot hid the exact terminal outcome")
		}
		return Message{Content: "Result received."}, nil
	})
	e := NewEngine(provider, base, "")
	if err := e.Turn(context.Background(), "Align without moving", func(event Event) {
		if event.Type == "robot_outcome" {
			notice = event.Text
		}
	}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestStandaloneAlignmentEndsOnControllerFailure(t *testing.T) {
	const earlierTiming = "LiDAR arrivals and odometry are delayed, repeated or out of sync."
	for _, tc := range []struct {
		prompt, reason, want string
	}{
		{"Localize with motion", "Discovery stopped: turn position drift 0.064 m exceeds 0.060 m (rotation 0.998/1.571 rad; odometry epoch 0).", "6.4 cm of position drift, above its 6.0 cm limit"},
		{"Align the robot", "Position search exhausted its available viewpoints without confirming alignment. Only parallel surface directions match. A second direction or a verified camera match is needed. Nearby moves were blocked at 2 headings: Discovery stopped: An obstacle or drop overlaps the movement or stopping area, including the safety margin.", "A corner with two mapped wall directions or a verified camera match could distinguish them. Nearby moves were blocked at 2 headings"},
		{"Align", "Stop was not acknowledged. Use the Go2 controller to verify it has stopped.", "Stop was not acknowledged."},
	} {
		t.Run(tc.prompt, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{
				"state": "failed", "message": tc.reason,
				"snapshot": map[string]any{"LatestObservationFault": map[string]string{"error": earlierTiming}},
			})
			if err != nil {
				t.Fatal(err)
			}
			base := &engineTestExecutor{tools: []Tool{{Name: "robot_command", RequiresApproval: true}}}
			base.run = func(context.Context, ToolCall) (string, error) { return string(raw), nil }
			rounds := 0
			agent := engineTestProvider(func(context.Context, []Message, []Tool, func(string)) (Message, error) {
				rounds++
				if rounds != 1 {
					t.Fatal("asked the model to reinterpret the terminal failure or try another heading")
				}
				return Message{ToolCalls: []ToolCall{{Name: "robot_command", Arguments: json.RawMessage(`{"action":"localize_active"}`)}}}, nil
			})
			e := NewEngine(agent, base, "")
			var outcome, rawResult, answer string
			if err := e.Turn(context.Background(), tc.prompt, func(event Event) {
				switch event.Type {
				case "robot_outcome":
					outcome = event.Text
				case "tool_result":
					rawResult = event.Text
				case "text":
					answer += event.Text
				}
			}, func(context.Context, ToolCall) (bool, error) { return true, nil }); err != nil {
				t.Fatal(err)
			}
			if len(base.calls) != 1 || rawResult != string(raw) || outcome != "" {
				t.Fatalf("expected one command, its raw receipt and no duplicate outcome: %v %q %q", base.calls, rawResult, outcome)
			}
			if !strings.Contains(answer, tc.want) || strings.Contains(answer, earlierTiming) {
				t.Fatalf("final answer was not grounded in the receipt: %q", answer)
			}
			history := e.Messages()
			if history[len(history)-1].Role != "assistant" || history[len(history)-1].Content != answer {
				t.Fatal("final answer missing from conversation")
			}
		})
	}
}

func TestAlignmentFailureLeavesOtherRequestsAndReceiptsToChat(t *testing.T) {
	call := ToolCall{Name: "robot_command", Arguments: json.RawMessage(`{"action":"localize_active"}`)}
	for _, prompt := range []string{"Align, then inspect the camera", "Why did localization fail?", "Align the robot and compare both attempts", "Can we align the robot?", "Go to the kitchen"} {
		if got := standaloneRobotAnswer(prompt, call, "failed: search exhausted", ""); got != "" {
			t.Fatalf("ended %q early: %q", prompt, got)
		}
	}
	for _, state := range []string{"completed", "rejected", "canceled", "running", "unknown"} {
		if got := standaloneRobotAnswer("Align", call, state+": controller message", ""); got != "" {
			t.Fatalf("used %q as a verified alignment failure", state)
		}
	}
	call.Arguments = json.RawMessage(`{"action":"stop"}`)
	raw := `{"state":"completed","message":"Stop acknowledged."}`
	_, notice := robotResultEvidence(call, raw)
	if notice != "completed: Stop acknowledged." || standaloneRobotAnswer("Align", call, notice, raw) != "" {
		t.Fatalf("changed independent Stop receipt: %q", notice)
	}
}

func TestStandaloneRobotOutcomeFinishesTurnWithCompactHistory(t *testing.T) {
	geometry := "[" + strings.Repeat(`{"X":0.125,"Z":1.234},`, 2048) + "{}]"
	for _, tc := range []struct{ prompt, args, state, message string }{
		{"Localize with motion", `{"action":"localize_active"}`, "completed", "Go2's position was confirmed."},
		{"Search for a blue chair", `{"action":"find_active","query":"blue chair"}`, "failed", "No safe next heading is available."},
		{"Find the pile of boxes", `{"action":"find_active","query":"pile of boxes"}`, "failed", "No safe next heading is available."},
	} {
		t.Run(tc.prompt, func(t *testing.T) {
			raw := `{"state":"` + tc.state + `","message":"` + tc.message + `","snapshot":{"Aligned":true,"Hazards":` + geometry + `}}`
			executor := &engineTestExecutor{tools: []Tool{{Name: "robot_command"}}}
			executor.run = func(context.Context, ToolCall) (string, error) { return raw, nil }
			rounds := 0
			provider := engineTestProvider(func(context.Context, []Message, []Tool, func(string)) (Message, error) {
				rounds++
				if rounds > 1 {
					t.Fatal("requested another model response after the terminal receipt")
				}
				return Message{ToolCalls: []ToolCall{{Name: "robot_command", Arguments: json.RawMessage(tc.args)}}}, nil
			})
			engine := NewEngine(provider, executor, "")
			if err := engine.Turn(context.Background(), tc.prompt, func(event Event) {
				if event.Type == "robot_outcome" {
					t.Errorf("receipt already supplies the final answer: %q", event.Text)
				}
			}, nil); err != nil {
				t.Fatal(err)
			}
			history := engine.Messages()
			reply, evidence := history[len(history)-1], history[len(history)-2]
			if reply.Role != "assistant" || !strings.Contains(reply.Content, tc.message) {
				t.Fatalf("missing final receipt message: %q", reply.Content)
			}
			if evidence.Role != "tool" || !json.Valid([]byte(evidence.Content)) || !strings.Contains(evidence.Content, `"HazardsCount":2049`) || len(evidence.Content) > 2048 {
				t.Fatal("oversized or incomplete robot evidence in next turn's history")
			}
		})
	}
}

func TestFailedSearchOnlyFinishesMatchingRequest(t *testing.T) {
	call := ToolCall{Name: "robot_command", Arguments: json.RawMessage(`{"action":"find_active","query":"pile of boxes"}`)}
	for _, prompt := range []string{"Find the chair", "Find the pile of boxes and tell me why the last search failed", "Go to the pile of boxes"} {
		if standaloneRobotAnswer(prompt, call, "failed: No safe heading.", "") != "" {
			t.Fatalf("ended %q early", prompt)
		}
	}
}

func TestLocalizationMissSpeaksPlainly(t *testing.T) {
	for _, tc := range []struct{ prompt, action, outcome string }{
		{"localize", "localize", "rejected: Only parallel surface directions match. This stationary LiDAR check needs a second mapped wall direction. No alignment was confirmed and no movement was requested."},
		{"localize with movement", "localize_active", "failed: Position search exhausted its available viewpoints without confirming alignment. Only parallel surface directions match."},
	} {
		call := ToolCall{Name: "robot_command", Arguments: json.RawMessage(`{"action":"` + tc.action + `"}`)}
		got := standaloneRobotAnswer(tc.prompt, call, tc.outcome, `{"snapshot":{"Aligned":false}}`)
		if !strings.HasPrefix(got, "I don't know where I am.") || !strings.Contains(got, "same wall") {
			t.Fatal(got)
		}
		if got := standaloneRobotAnswer(tc.prompt, call, tc.outcome, `{"snapshot":{"Aligned":true}}`); strings.Contains(got, "I don't know where I am") {
			t.Fatal(got)
		}
	}
}
