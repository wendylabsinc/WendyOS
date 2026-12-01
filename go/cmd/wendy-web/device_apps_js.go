//go:build js && wasm

package main

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

type deviceApp struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	State   string `json:"state"`
}

func deviceApps(life context.Context, conn *grpcclient.AgentConnection) ([]deviceApp, error) {
	ctx, cancel := context.WithTimeout(life, 30*time.Second)
	defer cancel()
	stream, err := conn.ContainerService.ListContainers(ctx, &agentpb.ListContainersRequest{})
	if err != nil {
		return nil, err
	}
	apps := []deviceApp{}
	for {
		row, err := stream.Recv()
		if err == io.EOF {
			return apps, nil
		}
		if err != nil {
			return nil, err
		}
		c := row.GetContainer()
		if c.GetAppName() == "" {
			return nil, errors.New("Device returned an unnamed app")
		}
		if len(apps) == 1000 {
			return nil, errors.New("Device app list exceeded the chat limit")
		}
		apps = append(apps, deviceApp{Name: c.GetAppName(), Version: c.GetAppVersion(), State: c.GetRunningState().String()})
	}
}
