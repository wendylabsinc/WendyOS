package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/places"
)

// Only a complete instruction to go to a recognized place can select this
// path. The place must also appear in the selected robot's live status.
func requestedPlace(prompt string) string {
	text := strings.ToLower(strings.TrimRight(strings.TrimSpace(prompt), ".!"))
	text = strings.TrimPrefix(text, "please ")
	for _, prefix := range []string{"go to ", "walk to ", "move to ", "navigate to "} {
		name, ok := strings.CutPrefix(text, prefix)
		if !ok {
			continue
		}
		name = strings.TrimSpace(strings.TrimPrefix(name, "the "))
		if label := places.CanonicalLabel(name); label != "" {
			return label
		}
		words := strings.Fields(name)
		if len(words) >= 2 {
			n, err := strconv.Atoi(words[len(words)-1])
			label := places.CanonicalLabel(strings.Join(words[:len(words)-1], " "))
			if err == nil && n > 0 && n <= 64 && label != "" && strconv.Itoa(n) == words[len(words)-1] {
				return label + " " + strconv.Itoa(n)
			}
		}
	}
	return ""
}

// A fresh chat can reach the first status read before its MCP connection
// is ready. Connect only to the preferred gateway and retry the read once.
type placeStatusLookup struct {
	serial, gateway string
	next            *ToolCall
}

func (l *placeStatusLookup) readStatus() {
	args := map[string]string{}
	if l.serial != "" {
		args["serial"] = l.serial
	}
	encoded, _ := json.Marshal(args)
	l.next = &ToolCall{Name: "robot_status", Arguments: encoded}
}

func (l *placeStatusLookup) observe(place string, result ToolResult, err error) (*ToolCall, string, error) {
	name := l.next.Name
	l.next = nil
	if err != nil {
		detail := strings.TrimSpace(result.Text)
		if name == "robot_status" && l.gateway != "" && strings.HasPrefix(detail, "[NOT_CONNECTED]") {
			args, _ := json.Marshal(map[string]string{"device": l.gateway})
			l.gateway = ""
			l.next = &ToolCall{Name: "device_connect", Arguments: args}
			return nil, "", nil
		}
		if name == "robot_status" && strings.Contains(detail, "No robot observations are active.") {
			return nil, "The controller has no active observations for this Go2. I couldn't check its map position or destinations.", nil
		}
		if detail != "" {
			return nil, "", fmt.Errorf("could not check the Go2 map: %s", detail)
		}
		return nil, "", err
	}
	if name == "device_connect" {
		l.readStatus()
		return nil, "", nil
	}
	if l.serial != "" && l.serial != result.RobotSerial {
		return nil, "", errors.New("the map status did not identify the localized Go2")
	}
	command, answer := namedPlaceNavigation(place, result)
	return command, answer, nil
}

func namedPlaceNavigation(name string, status ToolResult) (*ToolCall, string) {
	var state struct {
		Snapshot struct {
			Aligned, Moving, Disconnected bool
			ReadinessMessage              string
		}
		Destinations map[string]json.RawMessage
		Recognized   map[string]json.RawMessage `json:"recognized_places"`
		Pending      json.RawMessage            `json:"pending_command_receipt"`
		Unverified   json.RawMessage            `json:"pending_command_outcome"`
	}
	if status.RobotSerial == "" || json.Unmarshal([]byte(status.Text), &state) != nil || state.Pending != nil || state.Unverified != nil {
		return nil, ""
	}
	if state.Snapshot.Disconnected {
		if reason := strings.TrimSpace(state.Snapshot.ReadinessMessage); reason != "" {
			return nil, reason
		}
		return nil, "The Go2 observation stream disconnected. I couldn't check its current map position."
	}
	if !state.Snapshot.Aligned || state.Snapshot.Moving {
		return nil, ""
	}
	for _, places := range []map[string]json.RawMessage{state.Destinations, state.Recognized} {
		match := ""
		for label := range places {
			if strings.EqualFold(label, name) {
				if match != "" {
					return nil, fmt.Sprintf("The map contains multiple destinations named %q.", name)
				}
				match = label
			}
		}
		if match != "" {
			args, _ := json.Marshal(map[string]string{"action": "go_to", "destination": match, "serial": status.RobotSerial})
			return &ToolCall{Name: "robot_command", Arguments: args}, ""
		}
	}
	var choices []string
	for _, places := range []map[string]json.RawMessage{state.Destinations, state.Recognized} {
		for label := range places {
			if suffix, ok := strings.CutPrefix(strings.ToLower(label), name+" "); ok {
				if _, err := strconv.Atoi(suffix); err == nil {
					choices = append(choices, label)
				}
			}
		}
	}
	if len(choices) != 0 {
		sort.Strings(choices)
		return nil, "Which destination do you mean? The map lists " + strings.Join(choices, ", ") + "."
	}
	return nil, fmt.Sprintf("The current map has no destination named %q.", name)
}

// Saved destinations require a map frame. Check before allocating an identity:
// a rejected controller receipt is immutable and must never be replayed as a
// new movement after localization. Object approaches may use local odometry.
func (t *robotCommandTools) preflightNavigation(ctx context.Context, call ToolCall, args map[string]any, key string, step int, state *robotCommandTurn) (string, error) {
	if args["action"] != "go_to" {
		return "", nil
	}
	t.mu.Lock()
	known := t.pending != nil || state.commands[key][step] != nil || state.connectionChanged
	t.mu.Unlock()
	if known {
		return "", nil
	} // Existing goals retain their original receipt path.
	statusArgs := map[string]any{}
	if serial, ok := args["serial"].(string); ok && serial != "" {
		statusArgs["serial"] = serial
	}
	encoded, _ := json.Marshal(statusArgs)
	statusCall := ToolCall{ID: call.ID, Name: "robot_status", Arguments: encoded}
	available, err := t.base.ListTools(ctx)
	if err != nil {
		return "", err
	}
	allowed := false
	for _, tool := range available {
		if tool.Name == statusCall.Name && validateArguments(tool, encoded) == nil {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", errors.New("movement not started: robot_status is unavailable under the current policy; saved-destination alignment cannot be checked")
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	status, err := executeControlBase(readCtx, t.base, statusCall)
	if err != nil {
		return "", fmt.Errorf("movement not started: alignment status unavailable: %w", err)
	}
	serial := status.RobotSerial
	if requested, _ := args["serial"].(string); requested != "" {
		if serial != "" && requested != serial {
			return "", errors.New("movement not started: robot status target changed")
		}
		serial = requested
	}
	var result struct {
		Snapshot struct {
			Aligned *bool
			Frame   string
		}
	}
	if json.Unmarshal([]byte(status.Text), &result) != nil || result.Snapshot.Aligned == nil {
		return serial, errors.New("movement not started: robot_status did not provide verified alignment state")
	}
	if !*result.Snapshot.Aligned {
		return serial, errors.New("movement not started: saved-destination navigation needs alignment. The movement request permits one bounded localize_active prerequisite unless the user forbids extra motion. Announce it, call robot_command action localize_active, wait for completed and Aligned=true, then retry the original go_to arguments in this turn. No movement receipt was created. Do not proceed after failed, canceled or unknown localization.")
	}
	if frame, ok := args["room_frame"].(string); ok && !strings.EqualFold(frame, result.Snapshot.Frame) {
		return serial, errors.New("movement not started: the coordinates belong to a different room or model revision")
	}
	return serial, nil
}

// Make the prerequisite explicit in status evidence for small local models.
// This states conditional authority; a status question grants no motion.
func navigationPrerequisiteEvidence(result ToolResult) ToolResult {
	var payload map[string]any
	if json.Unmarshal([]byte(result.Text), &payload) != nil {
		return result
	}
	snapshot, _ := payload["snapshot"].(map[string]any)
	aligned, known := snapshot["Aligned"].(bool)
	if !known || aligned {
		return result
	}
	payload["saved_destination_prerequisite"] = map[string]any{
		"action":          "localize_active",
		"required_before": "go_to",
		"condition":       "Only for a requested go_to when extra motion is allowed. Direct walks use local odometry. For go_to, announce and execute robot_command action localize_active in this turn. Run one bounded attempt, follow its original receipt until completed with Aligned=true, then send the original go_to. Do not substitute a destination name for a room name; omit localization destination for automatic room selection. No motion for status-only, passive alignment or no-extra-motion requests. Resolve any pending movement receipt first. Failure, cancellation or unknown outcome blocks the go_to.",
	}
	data, err := json.Marshal(payload)
	if err == nil {
		result.Text = string(data)
	}
	return result
}
