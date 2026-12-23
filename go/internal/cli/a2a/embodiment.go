package a2a

import (
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// EmbodimentExtension describes deployment, not tool authority or physical
// readiness. It is an optional A2A extension; third-party cards remain valid.
const EmbodimentExtension = "https://wendy.dev/a2a/extensions/embodiment/v1"

type Embodiment struct {
	Kind      string `json:"kind"`
	DeviceID  string `json:"device_id,omitempty"`
	RobotType string `json:"robot_type,omitempty"`
}

func (e Embodiment) Validate() error {
	switch e.Kind {
	case "", "unknown", "physical", "simulated", "software":
	default:
		return errors.New("embodiment.kind must be physical, simulated, software, or unknown")
	}
	if e.DeviceID != "" {
		id, err := uuid.Parse(e.DeviceID)
		if err != nil || id == uuid.Nil || id.String() != e.DeviceID {
			return errors.New("embodiment.device_id must be a canonical nonzero device UUID")
		}
	}
	if len(e.RobotType) > 100 {
		return errors.New("embodiment.robot_type must be at most 100 bytes")
	}
	if (e.Kind == "software" || e.Kind == "" || e.Kind == "unknown") && e.RobotType != "" {
		return errors.New("embodiment.robot_type requires a physical or simulated robot")
	}
	return nil
}

func (e Embodiment) Normalized() Embodiment {
	if e.Kind == "" {
		e.Kind = "unknown"
	}
	return e
}

type AgentCapabilities struct {
	Extensions []AgentExtension `json:"extensions,omitempty"`
}

type AgentExtension struct {
	URI         string         `json:"uri"`
	Description string         `json:"description,omitempty"`
	Required    bool           `json:"required,omitempty"`
	Params      map[string]any `json:"params,omitempty"`
}

func (c AgentCard) Embodiment() (Embodiment, error) {
	result := Embodiment{Kind: "unknown"}
	found := false
	for _, extension := range c.Capabilities.Extensions {
		if extension.URI != EmbodimentExtension {
			continue
		}
		if found {
			return result, errors.New("duplicate embodiment extension")
		}
		found = true
		// Do not turn malformed remote assertions into trusted deployment facts.
		for key, target := range map[string]*string{"kind": &result.Kind, "device_id": &result.DeviceID, "robot_type": &result.RobotType} {
			if value, ok := extension.Params[key]; ok {
				text, ok := value.(string)
				if !ok {
					return Embodiment{}, fmt.Errorf("invalid embodiment %s", key)
				}
				*target = text
			}
		}
	}
	return result.Normalized(), result.Validate()
}
