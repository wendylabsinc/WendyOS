package commands

import (
	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
)

// fromRoute attaches a CLI provider only after the route has been resolved.
func fromRoute(selection *agentroute.Selection) *SelectedDevice {
	if selection == nil {
		return nil
	}
	picked := &SelectedDevice{Agent: selection.Agent, External: selection.Lite, Selector: selection.Selector, PinKey: selection.PinKey}
	if selection.Lite != nil {
		if selection.Lite.ConnectionInfo["type"] == "Cloud" {
			picked.Provider = &providers.MicroWendyProvider{}
		} else {
			picked.Provider = providers.ProviderForKey(selection.Lite.ProviderKey)
		}
	}
	return picked
}
