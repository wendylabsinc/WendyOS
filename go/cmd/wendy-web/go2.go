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
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	v2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

type robotArgs struct {
	Serial      string  `json:"serial,omitempty"`
	RequestID   string  `json:"requestId,omitempty"`
	Degrees     int     `json:"degrees,omitempty"`
	Distance    float64 `json:"distance,omitempty"`
	Destination string  `json:"destination,omitempty"`
	ReceiptID   string  `json:"receiptId,omitempty"`
}

func robotOperation(ctx context.Context, conn *grpcclient.AgentConnection, op deviceOperation) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, 43*time.Second)
	defer cancel()
	if op.Action == "go2_pairings" {
		list, err := conn.UnitreeService.ListUnitreePairings(ctx, &v2.ListUnitreePairingsRequest{})
		if err != nil {
			return nil, err
		}
		robots := []fields{}
		for _, r := range list.GetRobots() {
			if r.GetPaired() {
				robots = append(robots, fields{"serial": r.GetSerial(), "name": r.GetName(), "connected": r.GetConnected()})
			}
		}
		return fields{"robots": robots}, nil
	}
	req, err := twinRequest(op)
	if err != nil {
		return nil, err
	}
	stream, err := conn.ContainerService.ExecContainer(ctx)
	if err != nil {
		return nil, err
	}
	start := &pb.ExecContainerRequest_ExecStart{AppName: "dev.wendy.digital-twin", Command: []string{"/usr/local/bin/wendy-twin", "--proxy"}}
	if err := stream.Send(&pb.ExecContainerRequest{RequestType: &pb.ExecContainerRequest_Start{Start: start}}); err != nil {
		return nil, err
	}
	req.Close = true
	req.Header.Set("Content-Type", "application/json")
	var wire bytes.Buffer
	if err := req.Write(&wire); err != nil {
		return nil, err
	}
	if err := stream.Send(&pb.ExecContainerRequest{RequestType: &pb.ExecContainerRequest_StdinData{StdinData: wire.Bytes()}}); err != nil {
		return nil, err
	}
	// The proxy closes its downstream socket on EOF. Wait for the HTTP response
	// before canceling the exec stream so a slow controller can finish its reply.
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
				if _, err := writer.Write(data); err != nil {
					return
				}
			}
			if _, ok := item.GetResponseType().(*pb.ExecContainerResponse_ExitCode); ok {
				return
			}
		}
	}()
	resp, err := http.ReadResponse(bufio.NewReader(reader), req)
	if err != nil {
		return nil, fmt.Errorf("digital twin response unavailable (request %s): %w", op.RequestID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 1500))
		return nil, fmt.Errorf("digital twin HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(message)))
	}
	if op.Action == "go2_rooms" {
		var records []struct {
			Site struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"site"`
			Revision uint64 `json:"revision"`
			Removed  bool   `json:"removed"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&records); err != nil {
			return nil, err
		}
		rooms := []fields{}
		for _, row := range records {
			if !row.Removed {
				rooms = append(rooms, fields{"id": row.Site.ID, "name": row.Site.Name, "revision": row.Revision})
			}
		}
		return fields{"rooms": rooms}, nil
	}
	return robotResult(resp.Body, op)
}

func twinRequest(op deviceOperation) (*http.Request, error) {
	if op.Action == "go2_rooms" {
		return http.NewRequest("GET", "http://digital-twin/v1/rooms", nil)
	}
	body, err := robotRequest(op)
	if err != nil {
		return nil, err
	}
	return http.NewRequest("POST", "http://digital-twin/v1/robot/command", bytes.NewReader(body))
}

func robotRequest(op deviceOperation) ([]byte, error) {
	if op.Serial == "" || len(op.Serial) > 128 {
		return nil, errors.New("select a paired Go2 serial")
	}
	action := strings.TrimPrefix(op.Action, "go2_")
	id := op.RequestID
	body := fields{"action": action, "serial": op.Serial}
	switch action {
	case "receipt":
		id = op.ReceiptID
	case "status", "connect", "stop", "localize":
	case "forward", "backward", "left", "right":
		if op.Distance < 0.1 || op.Distance > 2 {
			return nil, errors.New("walk distance must be 0.1 to 2 metres")
		}
		body["distance_meters"] = op.Distance
	case "turn":
		if op.Degrees == 0 || op.Degrees < -180 || op.Degrees > 180 {
			return nil, errors.New("turn must be 1 to 180 degrees in either direction")
		}
		body["degrees"] = op.Degrees
	case "go_to", "remember":
		if strings.TrimSpace(op.Destination) == "" || len(op.Destination) > 80 {
			return nil, errors.New("select a named destination of at most 80 bytes")
		}
		body["destination"] = op.Destination
	default:
		return nil, errors.New("unknown Go2 operation")
	}
	if action != "status" && (len(id) < 8 || len(id) > 80) {
		return nil, errors.New("a command receipt ID is required")
	}
	body["request_id"] = id
	return json.Marshal(body)
}

func robotResult(r io.Reader, op deviceOperation) (fields, error) {
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(io.LimitReader(r, 8<<20)).Decode(&raw); err != nil || raw == nil {
		return nil, errors.New("invalid digital twin receipt")
	}
	out := fields{"serial": op.Serial, "requestId": op.RequestID}
	if op.Action == "go2_receipt" {
		out["requestId"] = op.ReceiptID
	}
	for _, key := range []string{"state", "message", "destinations", "recognized_places"} {
		if value, ok := raw[key]; ok {
			out[key] = value
		}
	}
	var snap map[string]json.RawMessage
	if json.Unmarshal(raw["snapshot"], &snap) == nil {
		for _, key := range []string{"Frame", "X", "Z", "Heading", "Aligned", "Moving", "Ready", "Disconnected", "MeasurementsReady", "ReadinessMessage", "Message"} {
			if value, ok := snap[key]; ok {
				out[key] = value
			}
		}
	}
	if _, ok := raw["state"]; !ok && (op.Action != "go2_status" || snap == nil) {
		return nil, errors.New("digital twin omitted the controller state")
	}
	return out, nil
}
