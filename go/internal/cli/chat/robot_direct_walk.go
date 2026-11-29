package chat

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const walkNumber = `(?:[0-9]+(?:\.[0-9]+)?|\.[0-9]+|one|two|half)`
const walkUnit = `(?:m|meters?|metres?|cm|centimeters?|centimetres?)`
const walkDistance = `(` + walkNumber + `)\s*(?:a )?(` + walkUnit + `)?`

var reverseRequest = regexp.MustCompile(`^(?:please )?(?:(?:walk|move|go|step) (?:back|backward|backwards)|back up|reverse)(?: (?:by )?` + walkDistance + `)?$`)
var reverseSuffix = regexp.MustCompile(`^(?:please )?(?:walk|move|go|step) ` + walkDistance + ` (?:back|backward|backwards)$`)
var negativeForward = regexp.MustCompile(`^(?:please )?(?:walk|move|go|step) forward (?:by )?[-−]` + walkDistance + `$`)
var distanceOnly = regexp.MustCompile(`^` + walkDistance + `$`)

const sideVerb = `(?:please )?(?:walk|move|go|step|sidestep|strafe) `
const sideDirection = `(?:to (?:the )?)?(left|right)`

var sideRequest = regexp.MustCompile(`^` + sideVerb + sideDirection + `(?: (?:by )?` + walkDistance + `)?$`)
var sideSuffix = regexp.MustCompile(`^` + sideVerb + walkDistance + ` ` + sideDirection + `$`)

var errWalkUnavailable = errors.New("walking direction unavailable")

type directWalk struct {
	direction string
	distance  float64
	serial    string
}

func walkText(text string) string {
	return strings.TrimRight(strings.ToLower(strings.Join(strings.Fields(text), " ")), ".!?")
}

func matchWalk(text string) (direction, number, unit string) {
	for _, pattern := range []*regexp.Regexp{reverseRequest, reverseSuffix, negativeForward} {
		if match := pattern.FindStringSubmatch(text); match != nil {
			return "backward", match[1], match[2]
		}
	}
	if match := sideRequest.FindStringSubmatch(text); match != nil {
		return match[1], match[2], match[3]
	}
	if match := sideSuffix.FindStringSubmatch(text); match != nil {
		return match[3], match[1], match[2]
	}
	return "", "", ""
}

func distanceQuestion(direction string) string {
	return "How far should Go2 walk " + direction + "? Choose 0.1 to 2 meters."
}

func requestedWalk(prompt string, history []Message) (*directWalk, string) {
	text := walkText(prompt)
	direction, number, unit := matchWalk(text)
	if direction == "" {
		match := distanceOnly.FindStringSubmatch(text)
		if match == nil {
			return nil, ""
		}
		// Only Chat's outstanding distance question permits a bare number to start motion.
		for i := len(history) - 1; i >= 0; i-- {
			if history[i].Role != "user" || distanceOnly.MatchString(walkText(history[i].Content)) {
				continue
			}
			direction, _, _ = matchWalk(walkText(history[i].Content))
			break
		}
		if direction == "" {
			return nil, ""
		}
		last := history[len(history)-1]
		if last.Role != "assistant" || last.Content != distanceQuestion(direction) {
			return nil, fmt.Sprintf("To request another walk, include the direction and distance, for example “walk %s 0.5 m”.", direction)
		}
		number, unit = match[1], match[2]
	}
	distance, _ := strconv.ParseFloat(number, 64)
	switch number {
	case "one":
		distance = 1
	case "two":
		distance = 2
	case "half":
		distance = .5
	}
	if strings.HasPrefix(unit, "c") {
		distance /= 100
	}
	if distance < .1 || distance > 2 {
		return nil, distanceQuestion(direction)
	}
	return &directWalk{direction: direction, distance: distance}, ""
}

func (w *directWalk) command() ToolCall {
	args := map[string]any{"action": w.direction, "distance_meters": w.distance}
	if w.serial != "" {
		args["serial"] = w.serial
	}
	encoded, _ := json.Marshal(args)
	return ToolCall{Name: "robot_command", Arguments: encoded}
}

func (w *directWalk) next(tools map[string]Tool) (ToolCall, error) {
	command := w.command()
	tool, ok := tools[command.Name]
	if !ok {
		return ToolCall{}, errors.New("robot commands are unavailable under the current session policy")
	}
	if validateArguments(tool, command.Arguments) != nil {
		return ToolCall{}, errWalkUnavailable
	}
	if w.serial == "" {
		call := ToolCall{Name: "robot_status", Arguments: json.RawMessage(`{}`)}
		status, ok := tools[call.Name]
		if !ok || validateArguments(status, call.Arguments) != nil {
			return ToolCall{}, errors.New("robot status is unavailable for the requested walk")
		}
		return call, nil
	}
	return command, nil
}

func (w *directWalk) modelTool(tool Tool) Tool {
	tool.Parameters = json.RawMessage(fmt.Sprintf(`{"type":"object","properties":{"action":{"type":"string","enum":[%q]}},"required":["action"],"additionalProperties":false}`, w.direction))
	tool.Description = fmt.Sprintf("robot_status identified Go2 %s for the requested %g m walk %s. Call this action if the operator's instructions and current status permit the walk. Chat supplies the distance and serial. The walk starts observations if needed, uses local odometry without map alignment, and checks fresh measurements, path clearance and stopping room before moving. This action checks the controller connection and stop state internally. It sends Stop at the target or on a motion fault. Report its receipt or the specific restriction that prevents the request.", w.serial, w.distance, w.direction)
	return tool
}

func (w *directWalk) observe(call ToolCall, out ToolResult, toolErr error) (string, error) {
	if call.Name == "robot_status" {
		// Walk commands can start observations on the selected
		// robot. The controller rechecks live measurements before dispatch.
		if toolErr != nil && !strings.Contains(out.Text, "No robot observations are active.") {
			return "", toolErr
		}
		if out.RobotSerial == "" {
			return "", errors.New("could not identify the Go2 for the requested walk")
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
		return "", errors.New("could not verify the walk receipt for the selected Go2")
	}
	switch receipt.State {
	case "completed":
		return fmt.Sprintf("Go2 walked %s %g m.", w.direction, w.distance), nil
	case "failed", "canceled", "rejected", "superseded":
		return strings.TrimSpace("Walk " + w.direction + " " + receipt.State + ". " + receipt.Message), nil
	default:
		return "", errors.New("the controller has not confirmed the requested walk")
	}
}
