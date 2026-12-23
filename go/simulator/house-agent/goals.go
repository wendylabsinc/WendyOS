package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/chat"
)

type condition struct {
	Property string `json:"property"`
	Target   any    `json:"target"`
}
type check struct {
	Property string `json:"property"`
	Target   any    `json:"target"`
	Observed any    `json:"observed"`
	Met      bool   `json:"met"`
}

var planTool = chat.Tool{Name: "house_plan", Description: "Declare all requested outcomes before acting. Temperature is measured degrees Celsius, cup_location is kitchen_pickup or living_room_dropoff. *_clean, light_on, dishwasher_on, trained_model, published_app and deployed_app targets are booleans. Use no conditions for read-only questions or remembering a preference. Conditions cannot be weakened after acceptance.", Parameters: json.RawMessage(`{"type":"object","properties":{"conditions":{"type":"array","maxItems":12,"items":{"type":"object","properties":{"property":{"type":"string","enum":["temperature_c","cup_location","kitchen_clean","living_room_clean","bedroom_clean","light_on","dishwasher_on","trained_model","published_app","deployed_app"]},"target":{"anyOf":[{"type":"number"},{"type":"string"},{"type":"boolean"}]}},"required":["property","target"],"additionalProperties":false}}},"required":["conditions"],"additionalProperties":false}`)}

func (t *houseTools) plan(raw json.RawMessage) (string, error) {
	if t.planned {
		return "", errors.New("outcomes are already fixed for this request")
	}
	var args struct {
		Conditions []condition `json:"conditions"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	if args.Conditions == nil || len(args.Conditions) > 12 {
		return "", errors.New("conditions must be an array with at most 12 outcomes")
	}
	seen := map[string]bool{}
	for _, c := range args.Conditions {
		if seen[c.Property] {
			return "", errors.New("each outcome may be declared once")
		}
		seen[c.Property] = true
		if c.Property == "deployed_app" && os.Getenv("WENDY_AGENT_SOCKET") == "" {
			return "", errors.New("container deployment is unavailable here; creating an app only requires published_app=true")
		}
		switch c.Property {
		case "temperature_c":
			v, ok := c.Target.(float64)
			if !ok || math.IsNaN(v) || math.IsInf(v, 0) || v < 18 || v > 30 {
				return "", errors.New("temperature target must be 18..30 degrees Celsius")
			}
		case "cup_location":
			if c.Target != "kitchen_pickup" && c.Target != "living_room_dropoff" {
				return "", errors.New("invalid cup destination")
			}
		case "kitchen_clean", "living_room_clean", "bedroom_clean", "light_on", "dishwasher_on", "trained_model", "published_app", "deployed_app":
			if _, ok := c.Target.(bool); !ok {
				return "", errors.New("outcome target must be boolean")
			}
		default:
			return "", errors.New("unknown outcome")
		}
	}
	t.conditions = args.Conditions
	t.planned = true
	t.house.event("plan", string(raw), "house_plan")
	return "Outcomes accepted. Execute the requested work and verify the resulting state.", nil
}

func (t *houseTools) prepare(ctx context.Context, prompt string) error {
	planning := `Route the user's request to exactly one tool. If the user asks a question about current information or to remember a preference, call house_read with {}. If the user requests changing appliances, moving robots, creating apps or training, call house_plan with only the requested outcomes. Do not invent actions. /no_think
Creating or writing an app means published_app=true only. Add deployed_app=true ONLY if the user explicitly asks to deploy or run its container. Training means trained_model=true. Robot cup delivery requires cup_location. All tasks concern a simulated house.`
	readTool := chat.Tool{Name: "house_read", Description: "Inspect house data or answer a read-only question, including camera localization, temperature, history and status. Does not change appliances or command robots.", Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)}
	if os.Getenv("WENDY_AGENT_SOCKET") == "" {
		planning += " Container deployment is unavailable in this host preview session. Never add deployed_app."
	}
	messages := []chat.Message{{Role: "system", Content: planning}, {Role: "user", Content: prompt}}
	for attempt := 0; attempt < 3; attempt++ {
		message, err := t.house.provider.Stream(ctx, messages, []chat.Tool{readTool, planTool}, func(string) {})
		if err != nil {
			return err
		}
		feedback := "Call house_read with {} for a question, or house_plan with only the requested changes."
		if len(message.ToolCalls) == 1 && message.ToolCalls[0].Name == "house_read" {
			var args map[string]any
			if json.Unmarshal(message.ToolCalls[0].Arguments, &args) == nil && args != nil && len(args) == 0 {
				_, err := t.plan(json.RawMessage(`{"conditions":[]}`))
				return err
			}
		}
		if len(message.ToolCalls) == 1 && message.ToolCalls[0].Name == "house_plan" {
			if _, err := t.plan(message.ToolCalls[0].Arguments); err == nil {
				return nil
			} else {
				feedback = err.Error()
			}
		}
		// The planning exchange is separate from execution and has no side effects.
		messages = append(messages, message)
		if len(message.ToolCalls) > 0 {
			for _, call := range message.ToolCalls {
				messages = append(messages, chat.Message{Role: "tool", ToolCallID: call.ID, Content: feedback})
			}
		} else {
			messages = append(messages, chat.Message{Role: "user", Content: feedback})
		}
		t.house.event("plan", "Retrying outcome plan: "+feedback, "house_plan")
	}
	return errors.New("model could not declare the requested outcomes")
}

func (t *houseTools) verify(ctx context.Context) ([]check, bool, error) {
	if !t.planned {
		return nil, false, errors.New("agent did not declare the requested outcomes")
	}
	var state struct {
		Sensors struct {
			Temperature float64 `json:"living_room_temperature_c"`
		} `json:"sensors"`
		Cup struct {
			Location string `json:"location"`
		} `json:"cup"`
		Dirt       map[string]float64 `json:"dirt"`
		Appliances map[string]struct {
			On bool `json:"on"`
		} `json:"appliances"`
	}
	if err := t.house.call(ctx, "GET", "/state", nil, &state); err != nil {
		return nil, false, err
	}
	all := true
	results := []check{}
	for _, c := range t.conditions {
		r := check{Property: c.Property, Target: c.Target}
		switch c.Property {
		case "temperature_c":
			r.Observed = state.Sensors.Temperature
			r.Met = math.Abs(state.Sensors.Temperature-c.Target.(float64)) <= .3
		case "cup_location":
			r.Observed = state.Cup.Location
			r.Met = r.Observed == c.Target
		case "light_on":
			r.Observed = state.Appliances["living_room_light"].On
			r.Met = r.Observed == c.Target
		case "dishwasher_on":
			r.Observed = state.Appliances["dishwasher"].On
			r.Met = r.Observed == c.Target
		case "trained_model":
			r.Observed = t.trained
			r.Met = r.Observed == c.Target
		case "published_app":
			r.Observed = t.published
			r.Met = r.Observed == c.Target
		case "deployed_app":
			r.Observed = t.deployed
			r.Met = r.Observed == c.Target
		default:
			room := strings.TrimSuffix(c.Property, "_clean")
			dirt, ok := state.Dirt[room]
			r.Observed = ok && dirt <= .01
			r.Met = r.Observed == c.Target
		}
		all = all && r.Met
		results = append(results, r)
	}
	return results, all, nil
}
func (t *houseTools) settle(ctx context.Context) ([]check, bool, error) {
	deadline := time.NewTimer(45 * time.Second)
	defer deadline.Stop()
	for {
		checks, ok, err := t.verify(ctx)
		if ok || err != nil {
			return checks, ok, err
		}
		onlyTemperature := true
		for _, c := range checks {
			if !c.Met && c.Property != "temperature_c" {
				onlyTemperature = false
			}
		}
		if !onlyTemperature {
			return checks, false, nil
		}
		select {
		case <-ctx.Done():
			return checks, false, ctx.Err()
		case <-deadline.C:
			return checks, false, nil
		case <-time.After(time.Second):
		}
	}
}
func verificationPrompt(checks []check, err error) string {
	if err != nil {
		return fmt.Sprintf("The task has not passed verification: %v. Declare all outcomes from the original user request with house_plan, then complete them.", err)
	}
	raw, _ := json.Marshal(checks)
	return "The task is unfinished. Independent sensor checks: " + string(raw) + ". Complete every unmet outcome using tools, then read the state. Do not merely summarize unfinished work."
}
