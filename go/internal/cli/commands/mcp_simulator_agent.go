package commands

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentupgrade"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
)

var simulatorUpdateConnect = connectSimulatorAgent
var simulatorUpdateResolve = resolveAgentArtifact
var simulatorUpdateUpload = deviceUpdateUpload

// CLI uploads retain the optional signature sidecar and GitHub API credentials.
func installSimulatorAgent(ctx context.Context, repair managedvm.AgentRepair) (*grpcclient.AgentConnection, string, error) {
	return (agentupgrade.SimulatorInstaller{Resolve: simulatorUpdateResolve, Upload: simulatorUpdateUpload}).Install(ctx, repair)
}
