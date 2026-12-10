// Package twinclient routes twin actions over the selected app's MCP entitlement.
package twinclient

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

	"github.com/wendylabsinc/wendy/go/internal/shared/twinaction"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const AppID = "dev.wendy.digital-twin"

var actionTools = map[string]string{
	"/v1/camera-alignment":     "camera_alignment",
	"/v1/g1-task":              "g1_task",
	"/v1/robot":                "robot_session",
	"/v1/robot/command":        "robot_command",
	"/v1/robot/tasks":          "robot_tasks",
	"/v1/robot/camera-target":  "robot_camera_target",
	"/v1/robot/find-object":    "robot_find_object",
	"/v1/robot/snapshot-place": "robot_snapshot_place",
	"/v1/robot/find-view":      "robot_find_view",
	"/v1/robot/localize-view":  "robot_localize_view",
}

func actionTool(path string) (tool, room string) {
	if name := actionTools[path]; name != "" {
		return name, ""
	}
	subpath, ok := strings.CutPrefix(path, "/v1/rooms/")
	if !ok {
		return "", ""
	}
	parts := strings.Split(subpath, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] != "go2" {
		return "", ""
	}
	switch parts[2] {
	case "control":
		return "room_go2_control", parts[0]
	case "registration":
		return "room_go2_registration", parts[0]
	}
	return "", ""
}

// Transport preserves the existing client HTTP abstraction. Only a confirmed
// pre-dispatch refusal for an older app without an entitlement can select the
// legacy action transport. Losing an acknowledgement never replays an action.
type Transport struct {
	Containers pb.WendyContainerServiceClient
	HTTP       http.RoundTripper
}

func (t Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	tool, _ := actionTool(req.URL.Path)
	if req.Method != http.MethodPost || tool == "" || t.Containers == nil {
		return t.HTTP.RoundTrip(req)
	}
	if req.Body == nil {
		return nil, errors.New("twin action requires a JSON body")
	}
	defer req.Body.Close()
	body, err := readBounded(req.Body, 44<<20)
	if err != nil {
		return nil, err
	}
	response, err := Call(req, t.Containers, body)
	if err != nil || response != nil {
		return response, err
	}
	legacy := req.Clone(req.Context())
	legacy.Body = io.NopCloser(bytes.NewReader(body))
	return t.HTTP.RoundTrip(legacy)
}

// Call returns nil, nil for read operations and for an installed twin that the
// agent explicitly reports as lacking MCP. Every other failure is terminal.
func Call(req *http.Request, containers pb.WendyContainerServiceClient, body []byte) (*http.Response, error) {
	tool, room := actionTool(req.URL.Path)
	if req.Method != http.MethodPost || tool == "" {
		return nil, nil
	}
	var op struct{ Operation string }
	if err := json.Unmarshal(body, &op); err != nil {
		return nil, err
	}
	if tool == "robot_session" && (op.Operation == "observe" || op.Operation == "video") ||
		tool == "robot_camera_target" && (op.Operation == "sources" || op.Operation == "snapshot") {
		return nil, nil
	}

	// Decode numeric fields as RawMessage. Operator sequences and nanosecond
	// receipt times may exceed the exact integer range of float64.
	var args map[string]json.RawMessage
	if err := json.Unmarshal(body, &args); err != nil || args == nil {
		return nil, errors.New("twin action requires a JSON object")
	}
	if room != "" {
		b, err := json.Marshal(room)
		if err != nil {
			return nil, err
		}
		args["room_id"] = b
	}
	if tool == "robot_command" && req.URL.Query().Get("on_floor_gap") == "localize_active" {
		args["localize_on_floor_gap"] = json.RawMessage("true")
	}
	if tool == "robot_session" {
		if req.Header.Get("Wendy-Preserve-Room-Alignment") == "true" {
			args["PreserveRoomAlignment"] = json.RawMessage("true")
		}
		if req.Header.Get("Wendy-Localization-Result") == "confirmed-frame" {
			args["ConfirmedFrameAvailable"] = json.RawMessage("true")
			if lens := req.Header.Get("Wendy-Go2-Native-Lens"); lens != "" {
				args["NativeLens"] = json.RawMessage(lens)
			}
		}
		if req.Header.Get("Wendy-Room-Geometry") == "chairs" {
			args["ChairGeometryAvailable"] = json.RawMessage("true")
		}
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	})
	if err != nil {
		return nil, err
	}
	md, _ := metadata.FromOutgoingContext(req.Context())
	md = md.Copy()
	md.Set("app-name", AppID)
	ctx, cancel := context.WithCancel(metadata.NewOutgoingContext(req.Context(), md))
	defer cancel()
	stream, err := containers.StreamMCP(ctx)
	if err == nil {
		var reply []byte
		reply, err = exchange(stream, body)
		if err == nil {
			return actionResult(reply)
		}
	}
	if status.Code(err) == codes.NotFound && status.Convert(err).Message() == "container \""+AppID+"\" has no mcp entitlement" {
		return nil, nil
	}
	return nil, err
}

type chunks struct {
	pb.WendyContainerService_StreamMCPClient
	remaining []byte
}

func (s *chunks) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		size := min(len(p), 32<<10)
		if err := s.Send(&pb.MCPChunk{Data: bytes.Clone(p[:size])}); err != nil {
			return n, err
		}
		n += size
		p = p[size:]
	}
	return n, nil
}

func (s *chunks) Read(p []byte) (int, error) {
	for len(s.remaining) == 0 {
		chunk, err := s.Recv()
		if err != nil {
			return 0, err
		}
		s.remaining = chunk.Data
	}
	n := copy(p, s.remaining)
	s.remaining = s.remaining[n:]
	return n, nil
}

func exchange(stream pb.WendyContainerService_StreamMCPClient, body []byte) ([]byte, error) {
	request, err := http.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("MCP-Protocol-Version", "2025-11-25")
	request.Close = true
	wire := &chunks{WendyContainerService_StreamMCPClient: stream}
	if err = request.Write(wire); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	// A send-side EOF is also how gRPC signals a pre-dispatch refusal. Recv
	// supplies the precise terminal status in that case.
	resp, err := http.ReadResponse(bufio.NewReader(wire), request)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("twin MCP transport returned HTTP %d", resp.StatusCode)
	}
	// Updated twins include both the structured payload and the legacy text.
	return readBounded(resp.Body, 128<<20)
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("twin MCP message exceeds size limit")
	}
	return data, nil
}

// RPCError indicates a JSON-RPC failure before a tool result was delivered.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (err *RPCError) Error() string { return fmt.Sprintf("twin MCP (%d): %s", err.Code, err.Message) }

func actionResult(body []byte) (*http.Response, error) {
	var reply struct {
		JSONRPC string    `json:"jsonrpc"`
		ID      int       `json:"id"`
		Error   *RPCError `json:"error"`
		Result  *struct {
			Meta struct {
				HTTPStatus int `json:"httpStatus"`
			} `json:"_meta"`
			Structured json.RawMessage `json:"structuredContent"`
			Content    []struct{ Type, Text string }
			IsError    bool
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		return nil, err
	}
	if reply.JSONRPC != "2.0" || reply.ID != 1 {
		return nil, errors.New("invalid twin MCP response identity")
	}
	if reply.Error != nil {
		return nil, reply.Error
	}
	r := reply.Result
	if r == nil {
		return nil, errors.New("missing twin MCP result")
	}
	code := r.Meta.HTTPStatus
	if code < 200 || code > 599 || r.IsError != (code >= 300) {
		return nil, fmt.Errorf("invalid twin MCP result status %d", code)
	}
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	var data []byte
	if len(r.Structured) != 0 {
		var result twinaction.Result
		if err := json.Unmarshal(r.Structured, &result); err != nil {
			return nil, fmt.Errorf("invalid structured twin action result: %w", err)
		}
		if result.OK == r.IsError || result.OK != (result.Error == nil) {
			return nil, errors.New("inconsistent twin MCP action result")
		}
		data = result.Payload
		if result.Error != nil {
			if result.Error.Code == "" || result.Error.Message == "" {
				return nil, errors.New("invalid twin MCP action error")
			}
			header.Set(twinaction.ErrorCodeHeader, result.Error.Code)
			if len(data) == 0 {
				header.Set("Content-Type", "text/plain; charset=utf-8")
				data = []byte(result.Error.Message)
			}
		} else if len(data) == 0 {
			return nil, errors.New("missing structured twin action result")
		} else if code == http.StatusNoContent {
			data = nil
		}
	} else {
		// Deployed twins predating structured results only return a text block.
		if len(r.Content) != 1 || r.Content[0].Type != "text" {
			return nil, errors.New("invalid twin MCP content")
		}
		data = []byte(r.Content[0].Text)
	}
	return &http.Response{StatusCode: code, Status: fmt.Sprintf("%d %s", code, http.StatusText(code)), Header: header, Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data))}, nil
}
