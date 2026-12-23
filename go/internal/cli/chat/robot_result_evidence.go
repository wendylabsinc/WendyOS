package chat

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Only complete a standalone alignment request. Diagnosis, conditional
// requests and compound goals still need a model turn with the full evidence.
var standaloneAlignment = regexp.MustCompile(`^(?:(?:can|could) you )?(?:please )?(?:align|locali[sz]e)(?: (?:the go2|my go2|go2|the robot|my robot|yourself|it))?(?: (?:with motion|with movement|without moving))?(?: in room [0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})?[.!?]?$`)

var turnDriftFailure = regexp.MustCompile(`^Discovery stopped: turn position drift ([0-9]+\.[0-9]{3}) m exceeds ([0-9]+\.[0-9]{3}) m \(rotation -?[0-9]+\.[0-9]{3}/[0-9]+\.[0-9]{3} rad; odometry epoch [0-9]+\)\.$`)

// Match only an already executed search. This check confers no motion authority.
var standaloneFind = regexp.MustCompile(`^(?:please )?(?:find|search for) ((?:the |an? )?([\pL\pN -]+))[.!]?$`)

// Model prose can deny the same action its tool call requests. Describe the
// request here and let the controller receipt report whether it ran.
func alignmentAnnouncement(call ToolCall) string {
	var args struct{ Action string }
	if call.Name == "robot_command" && json.Unmarshal(call.Arguments, &args) == nil {
		switch args.Action {
		case "localize_active":
			return "Requesting localization with motion."
		case "localize":
			return "Requesting localization without moving."
		}
	}
	return ""
}

func standaloneRobotAnswer(prompt string, call ToolCall, outcome, raw string) string {
	if call.Name != "robot_command" {
		return ""
	}
	var args struct{ Action, Query string }
	if json.Unmarshal(call.Arguments, &args) != nil {
		return ""
	}
	text := strings.ToLower(strings.TrimSpace(prompt))
	state, message, ok := strings.Cut(outcome, ": ")
	if !ok || message == "" {
		return ""
	}
	switch args.Action {
	case "find_active":
		match := standaloneFind.FindStringSubmatch(text)
		switch state {
		case "failed", "rejected", "canceled", "superseded":
			target := searchTarget(args.Query)
			if target == "" {
				return ""
			}
			// A pronoun conveys no automatic movement authority. Once the
			// controller has executed a search, name its actual target.
			if match != nil && match[1] == "it" {
				return fmt.Sprintf("Search for %q %s. %s", args.Query, state, message)
			}
			goal, _ := requestedObjectGoal(prompt)
			if (match != nil && searchTarget(match[1]) == target) || searchTarget(goal) == target {
				return "Search " + state + ". " + message
			}
		}
	case "localize", "localize_active":
		if !standaloneAlignment.MatchString(text) {
			return ""
		}
		var receipt struct{ Snapshot struct{ Aligned *bool } }
		if (state == "rejected" || state == "failed") && json.Unmarshal([]byte(raw), &receipt) == nil && receipt.Snapshot.Aligned != nil && !*receipt.Snapshot.Aligned {
			passiveMiss := args.Action == "localize" && strings.HasSuffix(message, "No alignment was confirmed and no movement was requested.")
			exhausted := args.Action == "localize_active" && (strings.HasPrefix(message, "Position search exhausted its available viewpoints without confirming alignment.") || strings.HasPrefix(message, "No new viewpoint in the last "))
			if passiveMiss || exhausted {
				reason := "I couldn't match this view to one place on the saved map."
				if strings.Contains(message, "More than one saved room fits this view.") {
					reason = "More than one saved room fits what I can see."
				} else if strings.Contains(message, "Only parallel surface directions match.") {
					reason = "Several places along the same wall fit what I can see."
				}
				if passiveMiss {
					prefix := ""
					if comparison, _, ok := strings.Cut(message, " saved maps. "); ok && strings.HasPrefix(comparison, "I checked ") {
						prefix = comparison + " saved maps. "
					}
					return "I don't know where I am. " + prefix + reason + " I stayed still."
				}
				return "I don't know where I am. " + reason + " I ran out of nearby viewpoints to check."
			}
		}
		if state == "failed" {
			return alignmentFailureAnswer(message)
		}
		if state == "completed" {
			var receipt struct{ Snapshot struct{ Aligned bool } }
			if json.Unmarshal([]byte(raw), &receipt) == nil && receipt.Snapshot.Aligned {
				return message
			}
		}
	}
	return ""
}

func alignmentFailureAnswer(reason string) string {
	if drift := turnDriftFailure.FindStringSubmatch(reason); drift != nil {
		measured, err1 := strconv.ParseFloat(drift[1], 64)
		limit, err2 := strconv.ParseFloat(drift[2], 64)
		if err1 == nil && err2 == nil {
			return fmt.Sprintf("Alignment failed. During the turn the controller measured %.1f cm of position drift, above its %.1f cm limit.", 100*measured, 100*limit)
		}
	}
	reason = strings.Replace(reason,
		"Only parallel surface directions match. A second direction or a verified camera match is needed.",
		"Several positions along the same wall fit the scan. A corner with two mapped wall directions or a verified camera match could distinguish them.", 1)
	return "Alignment failed. " + reason
}

// Shape only the model-facing copy. The transcript's raw tool result and the
// controller's cached receipts retain every original field unchanged.
func robotResultEvidence(call ToolCall, text string) (modelText, terminalNotice string) {
	if call.Name != "robot_command" && call.Name != "robot_status" {
		return text, ""
	}
	var body map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &body) != nil || body == nil {
		return text, ""
	}
	current, history := splitRobotSnapshotEvidence(body, true)
	outcome, receipt := takeRobotOutcome(body)
	var tracked map[string]json.RawMessage
	if raw, exists := body["pending_command_receipt"]; exists {
		var pending map[string]json.RawMessage
		if json.Unmarshal(raw, &pending) == nil && pending != nil {
			tracked, _ = takeRobotOutcome(pending)
			// A receipt snapshot describes that command, not necessarily the
			// fresh status snapshot returned alongside it.
			_, prior := splitRobotSnapshotEvidence(pending, false)
			for key, value := range prior {
				history["pending_command_receipt."+key] = value
			}
			body["pending_command_receipt"], _ = json.Marshal(pending)
		}
	}
	evidence := struct {
		Outcome map[string]json.RawMessage `json:"command_outcome,omitempty"`
		Tracked map[string]json.RawMessage `json:"tracked_command_outcome,omitempty"`
		Current map[string]json.RawMessage `json:"current_observation_readiness,omitempty"`
		Meaning string                     `json:"evidence_meaning"`
		Other   map[string]json.RawMessage `json:"controller_result"`
		History map[string]json.RawMessage `json:"historical_diagnostics,omitempty"`
	}{outcome, tracked, current,
		"command_outcome state/message is the controller's exact outcome; tracked_command_outcome belongs to the previously tracked command. Current readiness describes observations, not command completion. Historical diagnostics retain older packet faults, prior motion failures and a possibly latched legacy Message; they do not establish this command's cause or current readiness.",
		body, history}
	encoded, err := json.Marshal(evidence)
	if err != nil {
		return text, ""
	}
	if call.Name == "robot_command" {
		switch receipt.State {
		case "completed", "failed", "rejected", "canceled", "superseded":
			terminalNotice = receipt.State
			if receipt.Message != "" {
				terminalNotice += ": " + receipt.Message
			}
		}
	}
	return string(encoded), terminalNotice
}

var robotHistoricalFields = []string{"LatestObservationFault", "LastMotionFailure", "Message"}

func splitRobotSnapshotEvidence(body map[string]json.RawMessage, includeCurrent bool) (current, history map[string]json.RawMessage) {
	current, history = make(map[string]json.RawMessage), make(map[string]json.RawMessage)
	var snapshot map[string]json.RawMessage
	if json.Unmarshal(body["snapshot"], &snapshot) != nil || snapshot == nil {
		return current, history
	}
	// Large coordinate arrays can exhaust the model's tool-result budget.
	// Preserve the original geometry in the raw receipt.
	for _, field := range []string{"Hazards", "Route"} {
		if raw := snapshot[field]; len(raw) > 1024 {
			var points []json.RawMessage
			if json.Unmarshal(raw, &points) == nil {
				delete(snapshot, field)
				snapshot[field+"Count"] = json.RawMessage(strconv.Itoa(len(points)))
			}
		}
	}
	for _, key := range robotHistoricalFields {
		if value, exists := snapshot[key]; exists {
			history["snapshot."+key] = value
			delete(snapshot, key)
		}
	}
	for _, key := range []string{"ReadinessMessage", "IdleReadinessMessage", "Ready", "MeasurementsReady", "IdleMeasurementsReady", "ScanReady", "PoseReceivedAgeMS", "PoseCaptureAgeMS", "ScanAgeMS"} {
		if !includeCurrent {
			break
		}
		if value, exists := snapshot[key]; exists {
			current[key] = value
			delete(snapshot, key)
		}
	}
	body["snapshot"], _ = json.Marshal(snapshot)
	return current, history
}

func takeRobotOutcome(body map[string]json.RawMessage) (map[string]json.RawMessage, robotReceipt) {
	var receipt robotReceipt
	if json.Unmarshal(body["state"], &receipt.State) != nil {
		return nil, receipt
	}
	switch receipt.State {
	case "running", "completed", "failed", "rejected", "canceled", "superseded", "unknown":
	default:
		return nil, robotReceipt{}
	}
	if raw, exists := body["message"]; exists && json.Unmarshal(raw, &receipt.Message) != nil {
		return nil, robotReceipt{}
	}
	outcome := map[string]json.RawMessage{"state": body["state"]}
	delete(body, "state")
	if raw, exists := body["message"]; exists {
		outcome["message"] = raw
		delete(body, "message")
	}
	return outcome, receipt
}
