package a2a

import (
	"context"
	"errors"
	"strings"
)

// AgentCard contains the capabilities used by Wendy's text-task client. Other
// A2A card fields are deliberately ignored, never used to redirect credentials.
type AgentCard struct {
	Name                string            `json:"name"`
	Description         string            `json:"description"`
	Version             string            `json:"version"`
	SupportedInterfaces []AgentInterface  `json:"supportedInterfaces"`
	DefaultInputModes   []string          `json:"defaultInputModes"`
	DefaultOutputModes  []string          `json:"defaultOutputModes"`
	Capabilities        AgentCapabilities `json:"capabilities"`
	Skills              []AgentSkill      `json:"skills"`
}
type AgentInterface struct {
	URL             string `json:"url"`
	ProtocolBinding string `json:"protocolBinding"`
	ProtocolVersion string `json:"protocolVersion"`
}
type AgentSkill struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
}

// Discover reads the public card without sending the task credential. Discovery
// cannot change the user-configured endpoint, protocol, or trust roots.
func (c *Client) Discover(ctx context.Context) (AgentCard, error) {
	var card AgentCard
	if err := c.do(ctx, "GET", "/.well-known/agent-card.json", nil, &card, false); err != nil {
		return card, err
	}
	if strings.TrimSpace(card.Name) == "" || len(card.Skills) == 0 {
		return card, errors.New("agent card is missing a name or skills")
	}
	for _, endpoint := range card.SupportedInterfaces {
		if strings.TrimRight(endpoint.URL, "/") == c.URL && endpoint.ProtocolBinding == "HTTP+JSON" && endpoint.ProtocolVersion == Version {
			return card, nil
		}
	}
	return card, errors.New("agent card does not advertise A2A 1.0 HTTP+JSON at the configured endpoint")
}
