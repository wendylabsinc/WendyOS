// Package containerops operates on containers through a caller-owned service.
package containerops

import (
	"context"
	"fmt"
	"io"

	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func List(ctx context.Context, client agentpb.WendyContainerServiceClient) ([]*agentpb.AppContainer, error) {
	stream, err := client.ListContainers(ctx, &agentpb.ListContainersRequest{})
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}
	var containers []*agentpb.AppContainer
	for {
		resp, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("receiving container list: %w", err)
		}
		if c := resp.GetContainer(); c != nil {
			containers = append(containers, c)
		}
	}
	return containers, nil
}

func Start(ctx context.Context, client agentpb.WendyContainerServiceClient, app string) error {
	// The agent continues streaming output after acknowledging a detached start.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := client.StartContainer(ctx, &agentpb.StartContainerRequest{AppName: app, RestartPolicy: &agentpb.RestartPolicy{Mode: agentpb.RestartPolicyMode_UNLESS_STOPPED}})
	if err != nil {
		return err
	}
	return AwaitStarted(stream)
}

func AwaitStarted(stream interface {
	Recv() (*agentpb.RunContainerLayersResponse, error)
}) error {
	for {
		resp, err := stream.Recv()
		if err == io.EOF {
			return fmt.Errorf("agent closed the stream before confirming the container started")
		}
		if err != nil {
			return err
		}
		if resp.GetStarted() != nil {
			return nil
		}
	}
}
