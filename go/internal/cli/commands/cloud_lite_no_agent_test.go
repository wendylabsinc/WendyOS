package commands

import (
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// WDY-4630 B09: callers such as the MCP server tell a board without an agent
// from an unreachable one by this error, so the Lite refusals must carry it.
func TestLiteTargetRefusalsAreNoAgentErrors(t *testing.T) {
	_, err := selectedAgent(&SelectedDevice{External: &models.ExternalDevice{DisplayName: "Desk C6"}})
	if !errors.Is(err, grpcclient.ErrNoAgent) || err.Error() != "Desk C6 is a Wendy Lite device; this command needs a WendyOS agent" {
		t.Errorf("selectedAgent on a Lite board: %v", err)
	}
	if _, err := selectedAgent(&SelectedDevice{}); !errors.Is(err, grpcclient.ErrNoAgent) {
		t.Errorf("selectedAgent on a selection without an agent: %v", err)
	}
}
