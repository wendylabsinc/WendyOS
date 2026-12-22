package commands

import (
	"context"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshconnect"
)

var desktopMeshLocalCandidates = meshconnect.CachedLocalCandidates

func meshConnector() meshconnect.Connector {
	return meshconnect.Connector{Describe: describeOperatorMeshTarget, Connect: connectOperatorMeshSelector,
		Candidates: desktopMeshLocalCandidates, Local: desktopLocalDial}
}

func connectDesktopMeshAgent(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	return meshConnector().Agent(ctx, selector)
}
