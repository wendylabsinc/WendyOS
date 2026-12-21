package twin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/internal/shared/chairsurvey"
	"github.com/wendylabsinc/wendy/go/internal/shared/twinaction"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

// MCP carries the operator's existing handle, command sequence and request ID.
// Retrying a transport call must pass the same values through to the controller.
type robotSessionAction struct {
	twinrobot.Request
	PreserveRoomAlignment bool `json:"PreserveRoomAlignment,omitempty"`
}

func (s *Server) robotSessionAction(w http.ResponseWriter, r *http.Request) {
	var q robotSessionAction
	if !decode(w, r, &q, 16<<20) {
		return
	}
	q.Request.PreserveRoomAlignment = q.PreserveRoomAlignment
	s.runRobotRequest(w, r, q.Request)
}

type twinAction struct {
	name        string
	description string
	input       any
	outputs     []any
	handler     http.HandlerFunc
	required    string
	selector    string
	operations  string
	roomScoped  bool
}

// ActionMCPHandler serves the entitled action listener independently of the room API.
func (s *Server) ActionMCPHandler() http.Handler {
	s.initialize()
	protocol := mcpserver.NewMCPServer("dev.wendy.digital-twin", "1", mcpserver.WithToolCapabilities(false))
	actions := []twinAction{
		{name: "robot_command", description: "Send an operator command to the paired Go2, inspect its state, or recover a receipt. For direct keyboard control only, observe_manual starts passive sensors. Each confirmed manual_step requires that manual_session and a fresh request_id. Release the idle session with release_manual. Never schedule or replay a step.", input: robotCommandRequest{}, outputs: []any{twinrobot.CommandResult{}, manualObservationReply{}, commandStatusOutput{}, recalledObject{}, chairsurvey.Recall{}}, handler: s.robotCommand, required: "serial action", selector: "action",
			operations: "status observe_manual manual_step release_manual connect map_room stop turn forward backward left right go_to remember go_to_object receipt localize localize_active find_active count_active recall_object recall_survey"},
		{name: "robot_session", description: "Open, operate or close the map controller. Open takes Serial. Subsequent calls take Handle. Orders take an increasing Sequence. Poll renews the operator lease.", input: robotSessionAction{}, outputs: []any{twinrobot.Response{}}, handler: s.robotSessionAction, required: "Operation", selector: "Operation",
			operations: "open close poll stop align start-room destination surface-destination local-destination look timing underbody floor localize confirm reset-localization fuse match-room search-room room-camera-frame search search-poll find find-poll find-view"},
		{name: "robot_tasks", description: "Start an attended Go2 task queue or renew, inspect or stop the run by ID.", input: robotTaskRequest{}, outputs: []any{robotTaskStatus{}}, handler: s.robotTasks, required: "operation handle id", selector: "operation", operations: "start renew status stop"},
		{name: "g1_task", description: "Inspect G1 mapper readiness, recover position, select a floor target or run an attended walk or fetch.", input: g1TaskRequest{}, outputs: []any{g1InspectOutput{}, robotTaskStatus{}, g1Floor{}, floorTargetOutput{}, recoveryOutputSchema()}, handler: s.g1Task, required: "operation", selector: "operation", operations: "inspect recover floor floor-target start renew status stop"},
		{name: "robot_camera_target", description: "Project a pixel in a current calibrated camera view onto measured floor. Returns a short-lived target for an attended task.", input: cameraTargetRequest{}, outputs: []any{floorTargetOutput{}}, handler: s.robotCameraTarget, required: "operation handle view u v", selector: "operation", operations: "target"},
		{name: "robot_find_object", description: "Check a Go2 JPEG for an object. Include serial, camera_mode and gateway_received_unix_nanos to locate a navigable target.", input: robotFindRequest{}, outputs: []any{robotFindResponse{}}, handler: s.robotFindObject, required: "query image"},
		{name: "robot_snapshot_place", description: "Recognize and remember the place seen from a localized Go2 camera observation.", input: placeSnapshot{}, outputs: []any{nil}, handler: s.robotSnapshotPlace, required: "serial image gateway_received_unix_nanos"},
		{name: "robot_find_view", description: "Answer an active object search's pending view request with the corresponding fresh observation.", input: activeObjectViewRequest{}, outputs: []any{twinrobot.CommandResult{}}, handler: s.activeObjectView, required: "serial request_id view_id image gateway_received_unix_nanos camera_mode"},
		{name: "robot_localize_view", description: "Answer a localization job's pending camera request using its original request and view IDs.", input: activeObjectViewRequest{}, outputs: []any{twinrobot.CommandResult{}}, handler: s.localizationCameraView, required: "serial request_id view_id image gateway_received_unix_nanos camera_mode"},
		{name: "camera_alignment", description: "Begin, verify, commit or cancel a fixed camera's pose and lens calibration for a room.", input: cameraAlignmentRequest{}, outputs: []any{cameraAlignmentReply{}}, handler: s.cameraRequest, required: "operation", selector: "operation", operations: "begin verify commit cancel"},
		{name: "room_go2_control", description: "Acquire, poll or release the room controller, move to a room coordinate or stop Go2.", input: roomControlRequest{}, outputs: []any{roomControlReply{}}, handler: s.roomGo2Control, required: "room_id action", selector: "action", operations: "select poll release move stop", roomScoped: true},
		{name: "room_go2_registration", description: "Register the paired Go2 pose in a saved room using a measured odometry sample and room-model digest.", input: displayRegistration{}, outputs: []any{registrationOutput{}}, handler: s.registerDisplayGo2, required: "room_id serial frame room_sha256 odometry_sample_id x_m y_m heading_rad", roomScoped: true},
	}
	for _, action := range actions {
		protocol.AddTool(action.tool(), action.call)
	}
	s.addTwinReadings(protocol)
	s.addRoomGo2Readings(protocol)
	// The CLI's entitled StreamMCP connects at /. Direct clients use /mcp.
	// Keep room state, raw sensor reads and the health API off this listener.
	handler := mcpserver.NewStreamableHTTPServer(protocol, mcpserver.WithStateLess(true),
		mcpserver.WithDisableStreaming(true), mcpserver.WithMaxRequestBodyBytes((44<<20)+4096))
	mux := http.NewServeMux()
	mux.Handle("/{$}", handler)
	mux.Handle("/mcp", handler)
	return http.NewCrossOriginProtection().Handler(mux)
}

func (a twinAction) tool() mcp.Tool {
	schema := actionSchema(a.input)
	// Several request types carry fields shared by alternative operations.
	// Only require the fields that every operation of this tool takes.
	schema.Required = strings.Fields(a.required)
	if a.roomScoped {
		schema.Properties["room_id"] = &jsonschema.Schema{Type: "string", Format: "uuid"}
	}
	if a.selector != "" {
		for _, operation := range strings.Fields(a.operations) {
			schema.Properties[a.selector].Enum = append(schema.Properties[a.selector].Enum, operation)
		}
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		panic(fmt.Sprintf("encode schema for MCP tool %s: %v", a.name, err))
	}
	tool := mcp.NewToolWithRawSchema(a.name, a.description, raw)
	tool.RawOutputSchema = actionOutputSchema(a.outputs)
	return tool
}

func (a twinAction) call(ctx context.Context, call mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	body := call.Params.RawArguments // retain exact nanosecond timestamps and uint64 sequences
	if a.selector != "" {
		var choice struct{ Operation, Action string }
		err := json.Unmarshal(body, &choice)
		selected := choice.Operation
		if a.selector == "action" {
			selected = choice.Action
		}
		if err != nil || !slices.Contains(strings.Fields(a.operations), selected) {
			return actionResult(400, "Unsupported "+a.selector+" for "+a.name, "unsupported_operation"), nil
		}
	}
	var roomID string
	if a.roomScoped {
		var fields map[string]json.RawMessage
		if json.Unmarshal(body, &fields) != nil || json.Unmarshal(fields["room_id"], &roomID) != nil || !validID(roomID) {
			return actionResult(400, "Invalid room_id", "invalid_argument"), nil
		}
		delete(fields, "room_id")
		var err error
		body, err = json.Marshal(fields)
		if err != nil {
			return nil, err
		}
	}
	// Keep the domain handler's ordering, status code and request context.
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "/", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if a.roomScoped {
		r.SetPathValue("id", roomID)
	}
	response := httptest.NewRecorder()
	a.handler(response, r)
	return actionResult(response.Code, response.Body.String(), response.Header().Get(twinaction.ErrorCodeHeader)), nil
}
