package grpcclient

import "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"

// JobTransport projects the host shell and target used by jobops. Preserve
// mesh identity in artifact manifests even when traffic flows over a tunnel.
func (c *AgentConnection) JobTransport() (agentpb.WendyShellServiceClient, string, bool) {
	if c == nil {
		return nil, "", false
	}
	target := c.MeshHost
	if target == "" {
		target = c.Addr
	}
	if target == "" {
		target = c.Host
	}
	return c.ShellService, target, c.IsMTLS
}
