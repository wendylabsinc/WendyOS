package lanprobe

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// DialCandidates orders a device's LAN addresses by cable availability and
// route preference, deduplicating endpoints before applying the dial budget.
func DialCandidates(ctx context.Context, driver *agentdial.Dialer, dev models.LANDevice) []string {
	dev = driver.PreferCableCandidate(ctx, dev)
	base := AgentAddresses(dev)
	if len(dev.Addresses) == 0 {
		return base
	}
	port := AgentPort(dev)
	seen := make(map[string]bool, len(base))
	out := make([]string, 0, len(base)+len(dev.Addresses))
	for _, a := range base {
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	for _, ip := range driver.OrderRoutedDialCandidates(dev.Addresses, dev.WiredAddresses) {
		hp := agentdial.HostPort(ip, port)
		if seen[hp] {
			continue
		}
		seen[hp] = true
		out = append(out, hp)
	}
	if len(out) > agentdial.MaxDialCandidates {
		out = out[:agentdial.MaxDialCandidates]
	}
	return out
}
