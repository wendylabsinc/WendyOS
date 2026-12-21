package twin

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"golang.org/x/sync/singleflight"
)

// The schema 2 tools are independent of operator sessions. Snapshots and
// watches only expose observations. Gestures require a separate confirmation.
const (
	twinWatchInterval   = 5 * time.Second
	robotSampleInterval = 300 * time.Millisecond
	maxSafeInteger      = 1<<53 - 1
	maxTwinResult       = 56000 // includes the MCP result envelope in Bridge's worker
)

type robotCatalog struct {
	Schema     int           `json:"schema"`
	Instance   string        `json:"instance"`
	ObservedAt int64         `json:"observedAt"`
	Revision   uint64        `json:"revision"`
	Entities   []robotEntity `json:"entities"`
	nextSample time.Time
}

type robotEntity struct {
	Model3D      robotModel               `json:"model3d"`
	JointPose    *jointPose               `json:"jointPose,omitempty"`
	ID           string                   `json:"id"`
	Name         string                   `json:"name"`
	Kind         string                   `json:"kind"`
	Online       bool                     `json:"online"`
	UpdatedAt    *int64                   `json:"updatedAt"`
	Capabilities map[string]robotProperty `json:"capabilities"`
}

type robotProperty struct {
	Name     string  `json:"name"`
	Type     string  `json:"type"`
	Writable bool    `json:"writable"`
	Value    any     `json:"value"`
	Min      float64 `json:"min,omitempty"`
	Max      float64 `json:"max,omitempty"`
	Unit     string  `json:"unit,omitempty"`
}

func (r robotReading) entity() robotEntity {
	props := map[string]robotProperty{"status": {Name: "Status", Type: "text", Value: r.status}}
	if r.frame != "" {
		props["mapFrame"] = robotProperty{Name: "Map frame", Type: "text", Value: r.frame}
		props["positionAt"] = robotProperty{Name: "Position time", Type: "number", Value: r.positionAt, Min: 1, Max: maxSafeInteger, Unit: "ms"}
		props["positionX"] = robotProperty{Name: "Position X", Type: "number", Value: r.pose.X, Min: -10000, Max: 10000, Unit: "m"}
		props["positionY"] = robotProperty{Name: "Position Y", Type: "number", Value: r.pose.Y, Min: -10000, Max: 10000, Unit: "m"}
		props["heading"] = robotProperty{Name: "Heading", Type: "number", Value: r.pose.Heading, Min: -math.Pi, Max: math.Pi, Unit: "rad"}
	}
	out := robotEntity{ID: r.id, Name: r.name, Kind: "robot", Online: r.online, Capabilities: props}
	out.Model3D = go2Model
	if r.id == "g1-mapper" {
		out.Model3D = g1Model
	}
	if r.online && r.frame != "" {
		out.JointPose = r.joints
	}
	if r.updatedAt > 0 {
		out.UpdatedAt = &r.updatedAt
	}
	return out
}

type robotCursor struct {
	Instance string `json:"instance"`
	Revision uint64 `json:"revision"`
}

func readRobotCursor(raw json.RawMessage, watch bool) (robotCursor, bool) {
	var fields map[string]json.RawMessage
	if len(raw) == 0 {
		return robotCursor{}, !watch
	}
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return robotCursor{}, false
	}
	if !watch {
		return robotCursor{}, len(fields) == 0
	}
	var cursor robotCursor
	if len(fields) != 2 || json.Unmarshal(fields["instance"], &cursor.Instance) != nil ||
		len(cursor.Instance) != 32 || strings.ToLower(cursor.Instance) != cursor.Instance ||
		string(fields["revision"]) == "null" || json.Unmarshal(fields["revision"], &cursor.Revision) != nil || cursor.Revision > maxSafeInteger {
		return robotCursor{}, false
	}
	_, err := hex.DecodeString(cursor.Instance)
	return cursor, err == nil
}

// One in-flight sample across all viewers, on demand only. Mutable fields
// are used exclusively within the singleflight callback. A canceled watch
// stops waiting without canceling a shared read for another operator.
type robotFeed struct {
	read   func(context.Context) ([]robotReading, error)
	calls  singleflight.Group
	rows   []robotReading
	latest robotCatalog
}

func (f *robotFeed) sample() (any, error) {
	if !time.Now().Before(f.latest.nextSample) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		rows, err := f.read(ctx)
		if err != nil {
			return nil, err
		}
		now := time.Now()
		f.latest.nextSample = now.Add(robotSampleInterval)
		for i, row := range rows {
			if row.joints != nil {
				end := time.UnixMilli(row.joints.ObservedAt + 2000)
				if !now.Before(end) || row.joints.ObservedAt > now.UnixMilli() {
					rows[i].joints = nil
				} else if end.Before(f.latest.nextSample) {
					f.latest.nextSample = end
				}
			}
			if row.expiresAt == 0 {
				continue
			}
			expires := time.UnixMilli(row.expiresAt)
			if !now.Before(expires) {
				rows[i].expire()
			} else if expires.Before(f.latest.nextSample) {
				f.latest.nextSample = expires
			}
		}
		if !slices.EqualFunc(f.rows, rows, sameRobotState) {
			f.latest.Revision++
		}
		f.rows = rows
		f.latest.Entities = make([]robotEntity, len(rows))
		for i, row := range rows {
			f.latest.Entities[i] = row.entity()
		}
	}
	f.latest.ObservedAt = max(time.Now().UnixMilli(), f.latest.ObservedAt+1)
	return f.latest, nil
}

func (f *robotFeed) readSince(ctx context.Context, cursor robotCursor) (robotCatalog, error) {
	limit, cancel := context.WithTimeout(ctx, twinWatchInterval)
	defer cancel()
	var latest robotCatalog
	for limit.Err() == nil {
		result := f.calls.DoChan("robots", f.sample)
		select {
		case <-limit.Done():
			break
		case answer := <-result:
			if answer.Err != nil {
				return robotCatalog{}, answer.Err
			}
			latest = answer.Val.(robotCatalog)
			if latest.Instance != cursor.Instance || latest.Revision != cursor.Revision {
				return latest, nil
			}
			select {
			case <-limit.Done():
			case <-time.After(time.Until(latest.nextSample)):
			}
		}
	}
	if ctx.Err() != nil {
		return robotCatalog{}, ctx.Err()
	}
	if latest.Schema == 0 || time.Since(time.UnixMilli(latest.ObservedAt)) > time.Second {
		return robotCatalog{}, errors.New("robot readings timed out")
	}
	return latest, nil
}

func (s *Server) addTwinReadings(protocol *mcpserver.MCPServer) {
	instance := uuid.New()
	feed := &robotFeed{read: s.robotReadings, latest: robotCatalog{Schema: 2, Instance: hex.EncodeToString(instance[:])}}
	addRobotModels(protocol)
	s.addGestureTools(protocol, feed.latest.Instance)
	output, err := json.Marshal(actionSchema(robotCatalog{}))
	if err != nil {
		panic("invalid static twin robot catalog schema: " + err.Error())
	}
	for _, spec := range []struct{ name, description, input string }{
		{"twin_snapshot", "Read paired Go2 and configured G1 observations without taking control.", `{"type":"object","properties":{},"required":[],"additionalProperties":false}`},
		{"twin_watch", "Wait for a robot reading to change or a five-second heartbeat, then return the full catalog.", `{"type":"object","properties":{"instance":{"type":"string","pattern":"^[a-f0-9]{32}$"},"revision":{"type":"integer","minimum":0,"maximum":9007199254740991}},"required":["instance","revision"],"additionalProperties":false}`},
	} {
		tool := mcp.NewTool(spec.name, mcp.WithDescription(spec.description), mcp.WithRawInputSchema(json.RawMessage(spec.input)), mcp.WithRawOutputSchema(output),
			mcp.WithReadOnlyHintAnnotation(true), mcp.WithDestructiveHintAnnotation(false), mcp.WithIdempotentHintAnnotation(true), mcp.WithOpenWorldHintAnnotation(false))
		protocol.AddTool(tool, func(ctx context.Context, call mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			cursor, ok := readRobotCursor(call.Params.RawArguments, spec.name == "twin_watch")
			if !ok {
				return mcp.NewToolResultError("Invalid robot observation arguments."), nil
			}
			catalog, err := feed.readSince(ctx, cursor)
			if err != nil {
				return mcp.NewToolResultError("Robot observations unavailable. Refresh and retry."), nil
			}
			result := &mcp.CallToolResult{StructuredContent: catalog, Content: []mcp.Content{}}
			if encoded, err := json.Marshal(result); err != nil || len(encoded) > maxTwinResult {
				return mcp.NewToolResultError("The robot catalog exceeds the Bridge limit."), nil
			}
			return result, nil
		})
	}
}
