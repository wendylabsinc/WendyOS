package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/twinclient"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// SetRobotDialer reuses the CLI's authenticated digital-twin transport. No
// model-supplied host, port, shell command, or credential reaches this dialer.
func (s *mcpServer) SetRobotDialer(dial func(context.Context, *grpcclient.AgentConnection) (net.Conn, error)) {
	s.robotDial = dial
}

func (s *mcpServer) robotHTTP(conn *grpcclient.AgentConnection) *http.Client {
	return robotHTTPClient(conn.ContainerService, func(ctx context.Context) (net.Conn, error) {
		return s.robotDial(ctx, conn)
	})
}

func robotHTTPClient(containers agentpb.WendyContainerServiceClient, dial func(context.Context) (net.Conn, error)) *http.Client {
	legacy := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }}
	return &http.Client{Transport: twinclient.Transport{Containers: containers, HTTP: legacy}, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("digital-twin redirect refused") }}
}

func (s *mcpServer) registerRobotTools(srv *server.MCPServer) {
	register := func(name, description string, read bool, props ...mcpgo.ToolOption) {
		opts := append([]mcpgo.ToolOption{mcpgo.WithDescription(description)}, props...)
		if read {
			opts = append(opts, readOnly()...)
		} else {
			opts = append(opts, mutating()...)
		}
		opts = append(opts, openWorld()...)
		srv.AddTool(mcpgo.NewTool(name, opts...), s.handleRobotTool)
	}
	register("unitree_pairings", "Read saved Unitree Go2 pairings and their current connection status directly from the selected Wendy device. Does not scan, pair, or move a robot. Use this for 'is my Go2 paired?' instead of interactive wendy device pair commands.", true)
	serial := mcpgo.WithString("serial", mcpgo.Description("Serial returned by unitree_pairings. Omit when exactly one robot is paired; never invent one. Include a known serial for Stop to avoid a pairing lookup."))
	register("robot_recall_object", "Read historical camera sightings for this Go2 and the latest measured position in the gateway's saved rooms. Works without live odometry or camera access. Use room to restrict mapped sightings to a named room.", true, serial,
		mcpgo.WithString("query", mcpgo.Required(), mcpgo.Description("Object description as seen, e.g. blue chair.")), mcpgo.WithString("room", mcpgo.Description("Optional saved room name.")),
		mcpgo.WithBoolean("survey", mcpgo.Description("Read the latest completed chair count survey and its recorded positions, even when the Go2 is offline.")))
	register("robot_status", "Read Go2 state, named destinations and camera-recognized places (recognized_places). Before go_to, Aligned=false requires localize_active, then confirmed alignment. ReadinessMessage and readiness fields describe current state; LastMotionFailure is historical and legacy Message may preserve it. IdleMeasurementsReady and IdleReadinessMessage permit bounded passive matching while stationary, not movement; MeasurementsReady remains strict. Pass query to recall the last completed chair survey in the aligned room, including its timestamp, visible count, and measured positions. This only reads state. Align/localize defaults to bounded localize_active; use passive localize only for explicit no-motion requests. For inspection without observations, use robot_command action connect. For localization, call the localization action directly.", true, serial, mcpgo.WithString("query", mcpgo.Description("Object description for survey recall, e.g. blue chair.")))
	register("robot_command", "Control Go2. map_room creates a new LiDAR map by walking to measured nearby viewpoints. Use only for an explicit mapping request that permits walking, never as a fallback for failed localization. Before go_to, call robot_status; if unaligned, localize_active and await confirmed alignment, then go_to. Localization starts observations as needed. connect starts them for inspection. localize matches a saved room without motion; localize_active aligns with bounded motion when requested or needed before saved-destination go_to; obey no-extra-motion restrictions. Object search and approach use the local LiDAR map without room alignment. find_active searches query with fresh onboard views: five minutes, six turns, three nearby viewpoints and one backtrack of up to 0.6 m on measured clear floor; no prior object location or map required. It stops on a visual match, which does not authorize approach. count_active checks up to six headings with guarded turns in place, including after a match, and reports simultaneous counts per view. A completed chair survey includes survey.visible, the distinct observed count when survey.resolved is true and a lower bound otherwise. Hidden areas remain unchecked. These active actions use original receipt polling; never restart them. stop cancels. turn uses signed degrees. For a direct walk, select forward, backward, left or right and supply a positive distance measured by odometry. Left and right sidestep without turning. go_to accepts a saved name or room_frame with x_m and z_m on measured floor; go_to_object needs navigable evidence_id from robot_find_object. remember saves current map position. Plain align means localize_active unless motion is explicitly forbidden; never arbitrary turns. Motion goals last at most 30 seconds. Controller obstacle/freshness checks remain authoritative. Reuse request_id for retries. Report state/message; running is not completed. Recover prerequisites in this turn; never repeat failed movement. Both active actions include camera capture and motion under the current approval policy.", false, serial,
		mcpgo.WithString("action", mcpgo.Required(), mcpgo.Enum("connect", "map_room", "localize", "localize_active", "find_active", "count_active", "turn", "forward", "backward", "left", "right", "go_to", "go_to_object", "remember", "stop")),
		mcpgo.WithString("request_id", mcpgo.Required(), mcpgo.Description("Unique ID of 8 to 80 characters for this user command. Reuse for retries; never reuse for a different command.")),
		mcpgo.WithBoolean("receipt_only", mcpgo.Description("Runtime retry lookup: return the existing receipt for request_id without executing or starting observations. Missing receipts have unknown outcome.")),
		mcpgo.WithNumber("degrees", mcpgo.Description("For turn: integer degrees from -180 to 180, excluding zero. Positive turns left; negative turns right.")),
		mcpgo.WithNumber("distance_meters", mcpgo.Min(0.1), mcpgo.Max(2), mcpgo.Description("Distance to walk forward, backward, left or right in meters (0.1 to 2).")),
		mcpgo.WithString("query", mcpgo.Description("For find_active or count_active: one printable object description, 1 to 160 characters.")),
		mcpgo.WithString("model", mcpgo.Description("For find_active or count_active: optional installed local vision model; omit for automatic selection.")),
		mcpgo.WithString("evidence_id", mcpgo.Description("For go_to_object: opaque evidence_id from a navigable robot_find_object result. Never invent it.")),
		mcpgo.WithString("room_frame", mcpgo.Description("For coordinate go_to: room UUID/model revision UUID from the current aligned snapshot. Supply x_m and z_m on this room's measured floor.")),
		mcpgo.WithNumber("x_m", mcpgo.Description("Room X coordinate in metres for coordinate go_to.")),
		mcpgo.WithNumber("z_m", mcpgo.Description("Room Z coordinate in metres for coordinate go_to. The room's up axis is Y.")),
		mcpgo.WithString("destination", mcpgo.Description("For named go_to: a name from destinations or recognized_places. Omit for coordinate go_to. For remember: name for the current map position. For localize or localize_active: optional room name, full ID or unique eight-character ID prefix; omit to compare all saved maps with localization geometry.")))
}

func (s *mcpServer) handleRobotTool(ctx context.Context, req mcpgo.CallToolRequest) (result *mcpgo.CallToolResult, resultErr error) {
	dispatched := false
	resolvedSerial := ""
	defer func() {
		// Bind transport retries and Stop acknowledgement to the robot chosen
		// by this MCP connection, without making the model carry its identity.
		if result != nil && resolvedSerial != "" {
			if result.Meta == nil {
				result.Meta = &mcpgo.Meta{}
			}
			if result.Meta.AdditionalFields == nil {
				result.Meta.AdditionalFields = make(map[string]any)
			}
			result.Meta.AdditionalFields["robot_serial"] = resolvedSerial
		}
		if req.Params.Name == "robot_command" && !dispatched && result != nil && result.IsError {
			if fields, ok := result.StructuredContent.(map[string]any); ok {
				fields["command_not_started"] = true
			}
		}
	}()
	conn := s.GetConn()
	if conn == nil {
		return errNotConnected(), nil
	}
	serial := stringParam(req, "serial")
	// An explicit serial reaches its existing controller directly, especially
	// Stop. A slow pairing/account operation must not delay a known robot's stop.
	if req.Params.Name == "unitree_pairings" || serial == "" {
		if conn.UnitreeService == nil {
			return errResult(errCodeUnsupported, "Selected agent has no Unitree pairing service."), nil
		}
		listCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		listed, err := conn.UnitreeService.ListUnitreePairings(listCtx, &pb.ListUnitreePairingsRequest{})
		cancel()
		if err != nil {
			return errResult(codeFromGRPC(err), grpcErrString(err)), nil
		}
		rows := make([]map[string]any, 0, len(listed.GetRobots()))
		for _, r := range listed.GetRobots() {
			rows = append(rows, map[string]any{"serial": r.Serial, "name": r.Name, "address": r.Address, "paired": r.Paired, "connected": r.Connected})
		}
		if req.Params.Name == "unitree_pairings" {
			return okResult(map[string]any{"robots": rows}), nil
		}
		if len(listed.GetRobots()) != 1 || !listed.Robots[0].Paired {
			return errResult(errCodeInvalidArgument, "Choose one paired robot serial from unitree_pairings."), nil
		}
		serial = listed.Robots[0].Serial
	}
	resolvedSerial = serial
	if s.robotDial == nil {
		return errResult(errCodeUnsupported, "This MCP host does not provide the digital-twin transport."), nil
	}
	args := map[string]any{"serial": serial, "action": "status"}
	if req.Params.Name == "robot_status" && stringParam(req, "query") != "" {
		args["query"] = stringParam(req, "query")
	}
	if req.Params.Name == "robot_recall_object" {
		args["action"] = "recall_object"
		if survey, _ := req.GetArguments()["survey"].(bool); survey {
			args["action"] = "recall_survey"
		}
		args["query"] = stringParam(req, "query")
		args["destination"] = stringParam(req, "room")
	}
	if req.Params.Name == "robot_command" {
		for _, field := range []string{"action", "request_id", "degrees", "distance_meters", "destination", "room_frame", "x_m", "z_m", "evidence_id", "query", "model"} {
			if value, ok := req.GetArguments()[field]; ok {
				args[field] = value
			}
		}
		if args["action"] == "status" || args["action"] == "" {
			return errResult(errCodeInvalidArgument, "Specify a robot command action."), nil
		}
		if lookup, _ := req.GetArguments()["receipt_only"].(bool); lookup {
			args = map[string]any{"action": "receipt", "serial": serial, "request_id": args["request_id"]}
		}
	}
	body, err := json.Marshal(args)
	if err != nil {
		return errResult(errCodeInvalidArgument, err.Error()), nil
	}
	ctx, done := context.WithTimeout(ctx, 40*time.Second)
	defer done()
	client := s.robotHTTP(conn)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://digital-twin/v1/robot/command", bytes.NewReader(body))
	if err != nil {
		return errResult(errCodeInvalidArgument, err.Error()), nil
	}
	httpReq.Header.Set("Content-Type", "application/json")
	dispatched = true
	resp, err := client.Do(httpReq)
	if err != nil {
		return errResult(errCodeDeviceUnreachable, fmt.Sprintf("Digital-twin request failed; outcome is unknown. Retry with the same request_id: %v", err)), nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// This fixed command endpoint returns 400 only before controller
		// dispatch; controller outcomes are 200 receipts. A missing route also
		// cannot have dispatched. Other failures remain ambiguous.
		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusNotFound {
			dispatched = false
		}
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if resp.StatusCode == http.StatusNotFound {
			return errResult(errCodeUnsupported, "The digital-twin app needs the chat-control update."), nil
		}
		// Older gateways reject new actions before dispatch and return their
		// supported-action list. Preserve ordinary readiness and distance errors.
		detail := strings.TrimSpace(string(message))
		action, _ := args["action"].(string)
		if resp.StatusCode == http.StatusBadRequest && (action == "backward" || action == "left" || action == "right") && strings.HasPrefix(detail, "choose ") && strings.Contains(detail, "stop, turn,") && !strings.Contains(detail, action) {
			return errResult(errCodeUnsupported, "Update the digital-twin app on this gateway to walk "+action+"."), nil
		}
		return errResult(errCodeInvalidArgument, string(message)), nil
	}
	out, err := decodeRobotReceipt(resp.Body)
	if err != nil {
		result := errResult(errCodeInternal, "Could not read the robot receipt; command outcome remains unresolved: "+err.Error())
		result.StructuredContent.(map[string]any)["next_steps"] = []string{"Check the original request_id with receipt_only=true. Do not restart movement or infer completion from this response."}
		return result, nil
	}
	action := stringParam(req, "action")
	if req.Params.Name == "robot_command" && (action == "find_active" || action == "count_active" || action == "localize_active") {
		field, path := "object_search", "/v1/robot/find-view"
		if action == "localize_active" {
			field, path = "localization_camera", "/v1/robot/localize-view"
		}
		next, captureErr := provideRobotCameraView(ctx, serial, stringParam(req, "request_id"), out, field, path,
			func(ctx context.Context, serial string) (string, cameraSnapshot, int64, error) {
				return captureGo2SnapshotOnConn(ctx, conn, serial, true)
			}, client)
		if captureErr != nil {
			if action == "localize_active" && ctx.Err() == nil {
				// Camera support is optional for localization. The controller may
				// fall back to LiDAR, so keep following its acknowledged receipt.
				out["message"] = fmt.Sprint(out["message"]) + " Camera frame unavailable: " + captureErr.Error() + ". Following the same localization receipt; no motion was restarted."
				return okResult(out), nil
			}
			return errResult(errCodeDeviceUnreachable, "Robot camera handshake failed; use the same receipt to check its outcome, do not restart motion: "+captureErr.Error()), nil
		}
		out = next
	}
	return okResult(out), nil
}
