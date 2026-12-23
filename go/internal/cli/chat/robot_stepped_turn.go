package chat

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var steppedTurnRequest = regexp.MustCompile(`(?i)^(?:please )?(?:rotate|turn)(?: (left|right))? ([1-9][0-9]{0,2})(?: degrees?|°) at a time until ([1-9][0-9]{0,2})(?: degrees?|°)?[.!]?$`)

type steppedRobotTurn struct {
	increment, total, completed int
	direction                   int
	serial                      string
}

func requestedSteppedTurn(prompt string) *steppedRobotTurn {
	match := steppedTurnRequest.FindStringSubmatch(strings.TrimSpace(prompt))
	if match == nil {
		return nil
	}
	increment, _ := strconv.Atoi(match[2])
	total, _ := strconv.Atoi(match[3])
	if total > 180 || increment > total || (total+increment-1)/increment > 64 {
		return nil
	}
	direction := 0
	if strings.EqualFold(match[1], "left") {
		direction = 1
	} else if strings.EqualFold(match[1], "right") {
		direction = -1
	}
	return &steppedRobotTurn{increment: increment, total: total, direction: direction}
}

func (p *steppedRobotTurn) next() ToolCall {
	degrees := min(p.increment, p.total-p.completed)
	step := 1
	if degrees == p.increment {
		step += p.completed / p.increment
	}
	args, _ := json.Marshal(map[string]any{"action": "turn", "serial": p.serial, "degrees": degrees * p.direction, "step": step})
	return ToolCall{Name: "robot_command", Arguments: args}
}

// The model decides whether to start under the conversation's instructions.
// Bind its turn to the requested increment and the robot observed this turn
// before showing the approval. Only a completed receipt queues another step.
func (p *steppedRobotTurn) bind(calls []ToolCall) error {
	for i, call := range calls {
		if call.Name != "robot_command" {
			continue
		}
		var args struct {
			Action, Serial string
			Degrees        int
		}
		if json.Unmarshal(call.Arguments, &args) != nil || args.Action != "turn" {
			continue
		}
		if len(calls) != 1 || p.serial == "" || (args.Serial != "" && args.Serial != p.serial) {
			return errors.New("cannot start a stepped turn without one turn command for the robot in the current status")
		}
		if p.direction == 0 {
			p.direction = 1
			if args.Degrees < 0 {
				p.direction = -1
			}
		}
		degrees := args.Degrees * p.direction
		if degrees != min(p.increment, p.total-p.completed) && !(p.completed == 0 && degrees == p.total) {
			return errors.New("the turn command did not match the requested angle or direction")
		}
		calls[i].Arguments = p.next().Arguments
	}
	return nil
}

func (p *steppedRobotTurn) observe(call ToolCall, out ToolResult) (string, error) {
	if call.Name == "robot_status" {
		p.serial = out.RobotSerial
		return "", nil
	}
	var args struct {
		Action  string
		Degrees int
	}
	if call.Name != "robot_command" || json.Unmarshal(call.Arguments, &args) != nil || args.Action != "turn" {
		return "", nil
	}
	var receipt robotReceipt
	if json.Unmarshal([]byte(out.Text), &receipt) != nil || out.RobotSerial != p.serial {
		return "", errors.New("could not verify the turn receipt for the selected robot")
	}
	switch receipt.State {
	case "completed":
		p.completed += args.Degrees * p.direction
		if p.completed == p.total {
			return fmt.Sprintf("Completed the %d° turn in %d steps.", p.total, (p.total+p.increment-1)/p.increment), nil
		}
		return "", nil
	case "rejected", "failed", "canceled", "superseded":
		return fmt.Sprintf("%d° of %d° confirmed. The next %d° step was %s. %s", p.completed, p.total, args.Degrees*p.direction, receipt.State, receipt.Message), nil
	default:
		return "", errors.New("the controller has not confirmed the current turn step")
	}
}
