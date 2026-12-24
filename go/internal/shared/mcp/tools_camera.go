package mcp

import (
	"context"
	"errors"
	"math"
	"strings"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/camera"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Camera tools. The agent owns /dev/videoN -- StreamVideo multiplexes one
// capture to every subscriber -- so it is the only writer whose control changes
// survive a pipeline reopen. That makes these worth exposing to an agent: the
// loop they enable is "look at the picture, notice the exposure is wrong, fix
// it, put it back", and every step of it needs the device.
//
// Only local (USB/CSI) cameras have V4L2 controls; a network camera has none.
func (s *mcpServer) registerCameraTools(srv *server.MCPServer) {
	s.registerCameraSnapshotTool(srv)
	listOpts := []mcpgo.ToolOption{
		mcpgo.WithDescription("List the cameras attached to the connected device, with the id each control tool takes. Online means detected or reachable; a camera may still be in use by another application or fail to stream."),
	}
	listOpts = append(listOpts, readOnly()...)
	listOpts = append(listOpts, openWorld()...)
	srv.AddTool(mcpgo.NewTool("camera_list", listOpts...), s.handleCameraList)

	ctrlOpts := []mcpgo.ToolOption{
		mcpgo.WithDescription("Show a local camera's tunable controls (exposure, gain, zoom, focus, ...) with the current value, range and driver default. The list comes from the camera, so it is whatever that hardware supports."),
		mcpgo.WithNumber("device_id",
			mcpgo.Description("Camera id from camera_list (the N in /dev/videoN)"),
			mcpgo.Required(),
		),
	}
	ctrlOpts = append(ctrlOpts, readOnly()...)
	ctrlOpts = append(ctrlOpts, openWorld()...)
	srv.AddTool(mcpgo.NewTool("camera_controls", ctrlOpts...), s.handleCameraControls)

	setOpts := []mcpgo.ToolOption{
		mcpgo.WithDescription("Set tunable controls on a local camera. Values persist across stream reconnects and reboots unless persist=false. Call camera_controls first for the names and ranges this camera accepts."),
		mcpgo.WithNumber("device_id",
			mcpgo.Description("Camera id from camera_list"),
			mcpgo.Required(),
		),
		mcpgo.WithString("controls",
			mcpgo.Description(`Comma-separated name=value pairs, e.g. "auto_exposure=1,exposure_time_absolute=20". A mode control is applied before the control it gates.`),
		),
		mcpgo.WithString("reset",
			mcpgo.Description("Comma-separated control names to put back to the driver's default and stop persisting"),
		),
		mcpgo.WithBoolean("reset_all",
			mcpgo.Description("Put every control back to the driver's default and forget them all"),
		),
		mcpgo.WithBoolean("persist",
			mcpgo.Description("Re-apply on stream reconnect and reboot (default true)"),
		),
	}
	// Destructive: it overwrites persisted controls (reset_all clears them);
	// that reset can undo it does not make it non-destructive. Idempotent --
	// setting the same value twice lands the same camera state.
	setOpts = append(setOpts, destructive()...)
	setOpts = append(setOpts, idempotent()...)
	setOpts = append(setOpts, openWorld()...)
	srv.AddTool(mcpgo.NewTool("camera_set_control", setOpts...), s.handleCameraSetControl)
}

func (s *mcpServer) handleCameraList(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
	conn := s.GetConn()
	if conn == nil {
		return errNotConnected(), nil
	}
	devices, err := camera.List(ctx, conn.VideoService, camera.ListOptions{})
	if err != nil {
		return errResult(codeFromGRPC(err), grpcErrString(err)), nil
	}
	cams := make([]map[string]any, 0, len(devices))
	for _, d := range devices {
		online := d.GetOnline()
		switch d.GetTransport() {
		case agentpb.VideoTransport_VIDEO_TRANSPORT_UNKNOWN,
			agentpb.VideoTransport_VIDEO_TRANSPORT_USB,
			agentpb.VideoTransport_VIDEO_TRANSPORT_CSI:
			// Local cameras are listed only after a successful capture-device
			// query. Older agents leave Online unset for these entries.
			online = true
		}
		cams = append(cams, map[string]any{
			"device_id": d.GetId(),
			"name":      d.GetName(),
			"path":      d.GetPath(),
			"driver":    d.GetDriver(),
			"online":    online,
		})
	}
	return okResultBounded(map[string]any{"cameras": cams}, intParam(req, "max_bytes", 100000)), nil
}

func (s *mcpServer) handleCameraControls(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
	conn := s.GetConn()
	if conn == nil {
		return errNotConnected(), nil
	}
	id, err := cameraDeviceID(req)
	if err != nil {
		return errResultf(errCodeInvalidArgument, "%v", err), nil
	}
	controls, err := camera.ListControls(ctx, conn.VideoService, id)
	if err != nil {
		return errResult(codeFromGRPC(err), grpcErrString(err)), nil
	}
	out := make([]map[string]any, 0, len(controls))
	for _, c := range controls {
		out = append(out, map[string]any{
			"name":    c.GetName(),
			"value":   c.GetValue(),
			"minimum": c.GetMinimum(),
			"maximum": c.GetMaximum(),
			"step":    c.GetStep(),
			"default": c.GetDefaultValue(),
			"mutable": c.GetMutable(),
		})
	}
	return okResultBounded(map[string]any{"device_id": id, "controls": out},
		intParam(req, "max_bytes", 100000)), nil
}

func (s *mcpServer) handleCameraSetControl(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
	conn := s.GetConn()
	if conn == nil {
		return errNotConnected(), nil
	}
	id, err := cameraDeviceID(req)
	if err != nil {
		return errResultf(errCodeInvalidArgument, "%v", err), nil
	}

	controls, err := camera.ParseControlSettings(splitList(stringParam(req, "controls")))
	if err != nil {
		return errResult(errCodeInvalidArgument, err.Error()), nil
	}
	allResults, err := camera.ApplyControls(ctx, conn.VideoService, id, camera.ControlChanges{
		Set: controls, Persist: req.GetBool("persist", true),
		Reset: splitList(stringParam(req, "reset")), ResetAll: req.GetBool("reset_all", false),
	})
	if errors.Is(err, camera.ErrNoControlChanges) {
		return errResult(errCodeInvalidArgument, "nothing to do: give controls, reset, or reset_all"), nil
	}
	if err != nil {
		return errResult(codeFromGRPC(err), grpcErrString(err)), nil
	}
	results := make([]map[string]any, 0, len(allResults))
	for _, r := range allResults {
		entry := map[string]any{"name": r.GetName(), "applied": r.GetApplied()}
		// The reason a control did not apply is the useful half -- "this camera
		// has no control by that name" is actionable, a bare false is not.
		if d := r.GetDetail(); d != "" {
			entry["detail"] = d
		}
		results = append(results, entry)
	}
	return okResultBounded(map[string]any{"device_id": id, "results": results},
		intParam(req, "max_bytes", 100000)), nil
}

// cameraDeviceID reads the required device_id. Cameras are addressed by the N
// in /dev/videoN, which camera_list reports.
func cameraDeviceID(req mcpgo.CallToolRequest) (uint32, error) {
	n, err := cameraInteger(req, "device_id", -1, 0, math.MaxUint32)
	return uint32(n), err
}

// splitList turns "a,b , c" into [a b c], dropping empties so a trailing comma
// is not a control named "".
func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
