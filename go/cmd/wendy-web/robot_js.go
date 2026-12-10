//go:build js && wasm

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/twinclient"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	v2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func robotPairings(ctx context.Context, conn *grpcclient.AgentConnection) (any, error) {
	listed, err := conn.UnitreeService.ListUnitreePairings(ctx, &v2.ListUnitreePairingsRequest{})
	if err != nil {
		return nil, err
	}
	robots := []map[string]any{}
	for _, robot := range listed.Robots {
		if robot.Paired {
			robots = append(robots, map[string]any{"serial": robot.Serial, "name": robot.Name, "connected": robot.Connected})
		}
	}
	return robots, nil
}

// The worker reaches only the installed twin on the selected authenticated
// device. No page-supplied host, executable, application ID or port is accepted.
func robotTwin(ctx context.Context, conn *grpcclient.AgentConnection, data json.RawMessage) (any, error) {
	q, method, err := parseRobotRequest(data)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "http://digital-twin"+q.Path, bytes.NewReader(q.Body))
	if err != nil {
		return nil, err
	}
	if method == http.MethodPost {
		response, err := twinclient.Call(req, conn.ContainerService, q.Body)
		if err != nil {
			return nil, err
		}
		if response != nil {
			return readRobotResponse(response)
		}
	}
	stream, err := conn.ContainerService.ExecContainer(ctx)
	if err != nil {
		return nil, err
	}
	start := &pb.ExecContainerRequest_ExecStart{AppName: "dev.wendy.digital-twin", Command: []string{"/usr/local/bin/wendy-twin", "--proxy"}}
	if err = stream.Send(&pb.ExecContainerRequest{RequestType: &pb.ExecContainerRequest_Start{Start: start}}); err != nil {
		return nil, err
	}
	req.Close = true
	req.Header.Set("Content-Type", "application/json")
	var wire bytes.Buffer
	if err = req.Write(&wire); err != nil {
		return nil, err
	}
	if err = stream.Send(&pb.ExecContainerRequest{RequestType: &pb.ExecContainerRequest_StdinData{StdinData: wire.Bytes()}}); err != nil {
		return nil, err
	}
	reader, writer := io.Pipe()
	defer reader.Close()
	go func() {
		defer writer.Close()
		for {
			item, err := stream.Recv()
			if err != nil {
				writer.CloseWithError(err)
				return
			}
			if data := item.GetStdoutData(); len(data) > 0 {
				if _, err = writer.Write(data); err != nil {
					return
				}
			}
			if result, ok := item.GetResponseType().(*pb.ExecContainerResponse_ExitCode); ok {
				if result.ExitCode != 0 {
					writer.CloseWithError(fmt.Errorf("Digital twin proxy exited with code %d", result.ExitCode))
				}
				return
			}
		}
	}()
	response, err := http.ReadResponse(bufio.NewReader(reader), req)
	if err != nil {
		return nil, err
	}
	return readRobotResponse(response)
}

func readRobotResponse(response *http.Response) (any, error) {
	defer response.Body.Close()
	if response.StatusCode != 200 {
		message, _ := io.ReadAll(io.LimitReader(response.Body, 2048))
		return nil, fmt.Errorf("Digital twin: %s", strings.TrimSpace(string(message)))
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, (16<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(body) > 16<<20 || !json.Valid(body) {
		return nil, errors.New("Invalid or oversized digital twin response")
	}
	return json.RawMessage(body), nil
}
