package twin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	wire "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

func TestTwinMCPActionCatalogAndReceipts(t *testing.T) {
	q := robotCommandRequest{Action: "turn", Serial: "go2", RequestID: "existing-command", Degrees: 45}
	s := &Server{}
	session, address := testMCPSession(t, s)
	s.observers["go2"] = &robotSession{
		robot: &receiptOnlyRobot{}, commandReceipts: map[string]robotCommandReceipt{
			q.RequestID: {request: q, result: twinrobot.CommandResult{State: "completed", Message: "saved turn"}},
		},
	}
	catalog, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tools := map[string]*sdk.Tool{}
	outputs := map[string]*jsonschema.Resolved{}
	for _, tool := range catalog.Tools {
		tools[tool.Name] = tool
		var schema jsonschema.Schema
		b, err := json.Marshal(tool.OutputSchema)
		if err != nil {
			t.Fatal(err)
		}
		read := tool.Name == "twin_model" || tool.Name == "twin_snapshot" || tool.Name == "twin_watch" ||
			tool.Name == "room_go2_pairings" || tool.Name == "room_go2_battery" || tool.Name == "room_go2_pose" || tool.Name == "room_go2_scan"
		if read && (tool.Annotations == nil || !tool.Annotations.ReadOnlyHint) {
			t.Errorf("%s must be marked read-only", tool.Name)
		}
		if err := json.Unmarshal(b, &schema); err != nil || (!read && len(schema.OneOf) != 2) {
			t.Fatalf("%s output schema: %v", tool.Name, err)
		}
		outputs[tool.Name], err = schema.Resolve(nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	for name, prop := range map[string]string{"robot_tasks": "tasks", "robot_session": "PreserveRoomAlignment", "g1_task": "operation", "camera_alignment": "frame", "room_go2_control": "room_id"} {
		if tools[name] == nil {
			t.Fatalf("missing tool %s", name)
		}
		schema := tools[name].InputSchema.(map[string]any)
		if schema["properties"].(map[string]any)[prop] == nil {
			t.Errorf("%s missing parameter %s in %v", name, prop, schema)
		}
	}
	for _, test := range []struct {
		tool, args, text string
		code             int
	}{
		{"robot_command", `{"action":"turn","serial":"go2","request_id":"existing-command","degrees":45}`, "saved turn", 200},
		{"robot_command", `{"action":"turn","serial":"go2","request_id":"existing-command","degrees":90}`, "different command", 400},
		{"room_go2_control", `{"action":"select","room_id":"bad-id"}`, "Invalid room_id", 400},
		{"g1_task", `{"operation":"inspect"}`, `"configured":false`, 200},
		{"robot_snapshot_place", `{"serial":"go2","image":"","gateway_received_unix_nanos":1}`, "", 204},
		{"robot_session", `{"Operation":"video"}`, "Unsupported Operation", 400},
		{"robot_camera_target", `{"operation":"snapshot"}`, "Unsupported operation", 400},
	} {
		result, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: test.tool, Arguments: json.RawMessage(test.args)})
		if err != nil {
			t.Fatal(err)
		}
		if err := outputs[test.tool].Validate(result.StructuredContent); err != nil {
			t.Fatalf("%s output schema did not describe result: %v", test.tool, err)
		}
		envelope := result.StructuredContent.(map[string]any)
		if envelope["ok"] != (test.code < 300) {
			t.Fatalf("%s unexpected result: %+v", test.tool, envelope)
		}
		if test.code < 300 {
			if _, present := envelope["result"]; !present || (envelope["result"] == nil) != (test.code == 204) {
				t.Fatal(envelope)
			}
		} else if failure, ok := envelope["error"].(map[string]any); !ok || failure["code"] == "" || !strings.Contains(failure["message"].(string), test.text) {
			t.Fatal(envelope)
		}
		if test.tool == "robot_command" && result.IsError && envelope["error"].(map[string]any)["code"] != "request_id_conflict" {
			t.Fatalf("missing receipt conflict classification: %v", envelope)
		}
		if result.Meta["httpStatus"] != float64(test.code) || result.IsError != (test.code >= 300) || len(result.Content) != 1 || !strings.Contains(result.Content[0].(*sdk.TextContent).Text, test.text) {
			t.Fatalf("%s: %+v", test.tool, result)
		}
	}
	r, err := http.Get(address + "/v1/rooms")
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != 404 {
		t.Fatalf("room route on action listener: %d", r.StatusCode)
	}
}

// A tunnel disconnect during a long command must cancel the controller even if
// the user agent cannot deliver a second JSON-RPC cancellation notification.
func TestTwinMCPForwardsExactSensorTimeAndCancelsOnDisconnect(t *testing.T) {
	type input struct{ Timestamp uint64 }
	started := make(chan uint64, 1)
	stopped := make(chan struct{})
	action := twinAction{name: "check", input: input{}, outputs: []any{nil}, required: "Timestamp", handler: func(w http.ResponseWriter, r *http.Request) {
		var in input
		if !decode(w, r, &in, 256) {
			return
		}
		started <- in.Timestamp
		<-r.Context().Done()
		close(stopped)
	}}
	protocol := mcpserver.NewMCPServer("test", "1")
	protocol.AddTool(action.tool(), action.call)
	s := httptest.NewServer(mcpserver.NewStreamableHTTPServer(protocol, mcpserver.WithStateLess(true), mcpserver.WithDisableStreaming(true)))
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL+"/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"check","arguments":{"Timestamp":1800000000000000001}}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", wire.ProtocolVersion20251125)
	go func() {
		if resp, err := s.Client().Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	select {
	case ts := <-started:
		if ts != 1800000000000000001 {
			t.Fatal(ts)
		}
	case <-ctx.Done():
		t.Fatal("MCP action did not start")
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("action kept running after the request was canceled")
	}
}

func testMCPSession(t *testing.T, s *Server) (*sdk.ClientSession, string) {
	t.Helper()
	server := httptest.NewServer(s.ActionMCPHandler())
	t.Cleanup(server.Close)
	client := sdk.NewClient(&sdk.Implementation{Name: "wendy-app-proxy", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &sdk.StreamableClientTransport{Endpoint: server.URL, DisableStandaloneSSE: true}, &sdk.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, server.URL
}

func viewerRobotMCP(t *testing.T, s *Server) func(twinrobot.Request) (twinrobot.Response, error) {
	t.Helper()
	client, _ := testMCPSession(t, s)
	return func(q twinrobot.Request) (twinrobot.Response, error) {
		q.Handle = "operator"
		var response twinrobot.Response
		result, err := client.CallTool(t.Context(), &sdk.CallToolParams{Name: "robot_session", Arguments: robotSessionAction{Request: q, PreserveRoomAlignment: q.PreserveRoomAlignment}})
		if err != nil {
			return response, err
		}
		body := result.Content[0].(*sdk.TextContent).Text
		if result.IsError {
			return response, errors.New(body)
		}
		err = json.Unmarshal([]byte(body), &response)
		return response, err
	}
}

func TestRoomHTTPRejectsExecutableCalls(t *testing.T) {
	s := &Server{}
	room := s.Handler()
	for _, path := range []string{
		"/v1/robot/command", "/v1/robot/tasks", "/v1/camera-alignment", "/v1/g1-task",
		"/v1/robot/find-object", "/v1/robot/find-view", "/v1/robot/localize-view", "/v1/robot/snapshot-place",
		"/v1/rooms/123/go2/control", "/v1/rooms/123/go2/registration",
	} {
		w := httptest.NewRecorder()
		room.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader("{}")))
		if w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s reached action handler: %d", path, w.Code)
		}
	}
	for path, args := range map[string]string{
		"/v1/robot":               `{"Operation":"poll","Handle":"operator"}`,
		"/v1/robot/camera-target": `{"operation":"target"}`,
	} {
		w := httptest.NewRecorder()
		room.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader(args)))
		if w.Code != http.StatusGone {
			t.Errorf("%s still permits an executable operation: %d", path, w.Code)
		}
	}
}
