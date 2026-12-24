package commands

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// DesktopStartApp waits for the agent's started acknowledgement, then detaches.
func DesktopStartApp(ctx context.Context, conn *grpcclient.AgentConnection, app string) error {
	stream, err := conn.ContainerService.StartContainer(ctx, &pb.StartContainerRequest{AppName: app, RestartPolicy: &pb.RestartPolicy{Mode: pb.RestartPolicyMode_UNLESS_STOPPED}})
	if err != nil {
		return err
	}
	return awaitStarted(stream)
}
