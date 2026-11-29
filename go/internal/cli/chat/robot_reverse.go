package chat

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// A distance by itself can answer our clarification, but cannot repeat a walk.
const reverseDistanceQuestion = "How far should Go2 walk backward? Choose 0.1 to 2 meters."

var errReverseUnavailable = errors.New("This session does not offer a backward walk. Use the updated Wendy CLI and digital-twin app for guarded reverse walking.")

const reverseNumber = `(?:[0-9]+(?:\.[0-9]+)?|\.[0-9]+|one|two|half)`
const reverseUnit = `(?:m|meters?|metres?|cm|centimeters?|centimetres?)`
const reverseDistance = `(` + reverseNumber + `)\s*(?:a )?(` + reverseUnit + `)?`

var reverseRequest = regexp.MustCompile(`^(?:please )?(?:(?:walk|move|go|step) (?:back|backward|backwards)|back up|reverse)(?: (?:by )?` + reverseDistance + `)?$`)
var reverseSuffix = regexp.MustCompile(`^(?:please )?(?:walk|move|go|step) ` + reverseDistance + ` (?:back|backward|backwards)$`)
var negativeForward = regexp.MustCompile(`^(?:please )?(?:walk|move|go|step) forward (?:by )?[-−]` + reverseDistance + `$`)
var distanceOnly = regexp.MustCompile(`^` + reverseDistance + `$`)

type reverseWalk struct {
	distance float64
	serial   string
}

func reverseText(text string) string {
	return strings.TrimRight(strings.ToLower(strings.Join(strings.Fields(text), " ")), ".!?")
}

func reverseMatch(text string) []string {
	for _, pattern := range []*regexp.Regexp{reverseRequest, reverseSuffix, negativeForward} {
		if match := pattern.FindStringSubmatch(text); match != nil {
			return match
		}
	}
	return nil
}

func requestedReverse(prompt string, history []Message) (*reverseWalk, string) {
	text := reverseText(prompt)
	match := reverseMatch(text)
	if match == nil {
		match = distanceOnly.FindStringSubmatch(text)
		if match == nil {
			return nil, ""
		}
		// Only our outstanding clarification permits a bare distance to specify motion.
		if len(history) > 0 && history[len(history)-1].Role == "assistant" && history[len(history)-1].Content == errReverseUnavailable.Error() {
			return nil, errReverseUnavailable.Error()
		}
		if len(history) == 0 || history[len(history)-1].Role != "assistant" || history[len(history)-1].Content != reverseDistanceQuestion {
			for i := len(history) - 1; i >= 0; i-- {
				if history[i].Role != "user" {
					continue
				}
				previous := reverseText(history[i].Content)
				if distanceOnly.MatchString(previous) {
					continue
				}
				if reverseMatch(previous) != nil {
					return nil, "To request another backward walk, include the direction and distance, for example “walk back 0.5 m”."
				}
				break
			}
			return nil, ""
		}
	}
	distance, _ := strconv.ParseFloat(match[1], 64)
	switch match[1] {
	case "one":
		distance = 1
	case "two":
		distance = 2
	case "half":
		distance = .5
	}
	if strings.HasPrefix(match[2], "c") {
		distance /= 100
	}
	if distance < .1 || distance > 2 {
		return nil, reverseDistanceQuestion
	}
	return &reverseWalk{distance: distance}, ""
}

func (w *reverseWalk) command() ToolCall {
	args := map[string]any{"action": "backward", "distance_meters": w.distance}
	if w.serial != "" {
		args["serial"] = w.serial
	}
	encoded, _ := json.Marshal(args)
	return ToolCall{Name: "robot_command", Arguments: encoded}
}

func (w *reverseWalk) next(tools map[string]Tool) (ToolCall, error) {
	command := w.command()
	tool, ok := tools[command.Name]
	if !ok {
		return ToolCall{}, errors.New("robot commands are unavailable under the current session policy")
	}
	if validateArguments(tool, command.Arguments) != nil {
		return ToolCall{}, errReverseUnavailable
	}
	if w.serial == "" {
		call := ToolCall{Name: "robot_status", Arguments: json.RawMessage(`{}`)}
		status, ok := tools[call.Name]
		if !ok || validateArguments(status, call.Arguments) != nil {
			return ToolCall{}, errors.New("robot status is unavailable for the backward walk")
		}
		return call, nil
	}
	return command, nil
}

func (w *reverseWalk) modelTool(tool Tool) Tool {
	tool.Parameters = json.RawMessage(`{"type":"object","properties":{"action":{"type":"string","enum":["backward"]}},"required":["action"],"additionalProperties":false}`)
	tool.Description = fmt.Sprintf("Request the operator's %g m backward walk on Go2 %s if the current instructions permit it. Chat supplies the distance and robot identity.", w.distance, w.serial)
	return tool
}

func (w *reverseWalk) observe(call ToolCall, out ToolResult, toolErr error) (string, error) {
	if call.Name == "robot_status" {
		// Forward and backward goals can start observations on the selected
		// robot. The controller rechecks live measurements before dispatch.
		if toolErr != nil && !strings.Contains(out.Text, "No robot observations are active.") {
			return "", toolErr
		}
		if out.RobotSerial == "" {
			return "", errors.New("could not identify the Go2 for the backward walk")
		}
		w.serial = out.RobotSerial
		return "", nil
	}
	if toolErr != nil {
		if message, ok := strings.CutPrefix(strings.TrimSpace(out.Text), "[UNSUPPORTED] "); out.CommandNotStarted && ok {
			return message, nil
		}
		return "", toolErr
	}
	var receipt robotReceipt
	if json.Unmarshal([]byte(out.Text), &receipt) != nil || out.RobotSerial != w.serial {
		return "", errors.New("could not verify the backward walk receipt for the selected Go2")
	}
	switch receipt.State {
	case "completed":
		return fmt.Sprintf("Go2 walked backward %g m.", w.distance), nil
	case "failed", "canceled", "rejected", "superseded":
		return strings.TrimSpace("Backward walk " + receipt.State + ". " + receipt.Message), nil
	default:
		return "", errors.New("the controller has not confirmed the backward walk")
	}
}
