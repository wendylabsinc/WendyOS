package twin

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// Only the bundled, immutable GLBs can be read. No URL or file lookup comes
// from the request, room, pairing or mapper.
var (
	//go:embed models/g1.glb
	g1GLB []byte
	//go:embed models/go2.glb
	go2GLB   []byte
	g1Model  = modelDescriptor(g1GLB)
	go2Model = modelDescriptor(go2GLB)
)

type robotModel struct {
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
}

func modelDescriptor(data []byte) robotModel {
	sum := sha256.Sum256(data)
	return robotModel{hex.EncodeToString(sum[:]), len(data)}
}

const modelChunkSize = 384 * 1024

type modelChunk struct {
	SHA256 string `json:"sha256"`
	Offset int    `json:"offset"`
	Data   []byte `json:"data"`
}

func addRobotModels(protocol *mcpserver.MCPServer) {
	output, err := json.Marshal(actionSchema(modelChunk{}))
	if err != nil {
		panic(err)
	}
	tool := mcp.NewTool("twin_model", mcp.WithDescription("Read one 384 KiB chunk of an advertised GLB by digest and byte offset."),
		mcp.WithRawInputSchema(json.RawMessage(`{"type":"object","properties":{"sha256":{"type":"string","pattern":"^[a-f0-9]{64}$"},"offset":{"type":"integer","minimum":0,"maximum":8388607,"multipleOf":393216}},"required":["sha256","offset"],"additionalProperties":false}`)),
		mcp.WithRawOutputSchema(output), mcp.WithReadOnlyHintAnnotation(true), mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true), mcp.WithOpenWorldHintAnnotation(false))
	protocol.AddTool(tool, func(_ context.Context, call mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var q struct {
			SHA256 string `json:"sha256"`
			Offset *int   `json:"offset"`
		}
		if !gestureInput(call.Params.RawArguments, &q, "sha256", "offset") || q.Offset == nil {
			return mcp.NewToolResultError("Invalid model request."), nil
		}
		var data []byte
		switch q.SHA256 {
		case g1Model.SHA256:
			data = g1GLB
		case go2Model.SHA256:
			data = go2GLB
		}
		at := *q.Offset
		if at < 0 || at >= len(data) || at%modelChunkSize != 0 {
			return mcp.NewToolResultError("Unknown model or invalid offset."), nil
		}
		chunk := modelChunk{q.SHA256, at, data[at:min(at+modelChunkSize, len(data))]}
		return &mcp.CallToolResult{StructuredContent: chunk, Content: []mcp.Content{}}, nil
	})
}

// A display observation never establishes connectivity, location or control.
type jointPose struct {
	ObservedAt int64     `json:"observedAt"`
	Positions  []float64 `json:"positions"`
}

func measuredJoints(at int64, positions []float64, count int, now time.Time) *jointPose {
	if len(positions) != count || at <= 0 || at > now.UnixMilli() || now.UnixMilli()-at >= 2000 {
		return nil
	}
	for _, q := range positions {
		if !(math.Abs(q) <= 2*math.Pi) {
			return nil
		}
	}
	return &jointPose{at, positions}
}

func g1Joints(raw json.RawMessage, now time.Time) *jointPose {
	// Reject null entries rather than interpreting them as zero radians.
	var sample struct {
		At int64      `json:"observedAt"`
		Q  []*float64 `json:"positions"`
	}
	if len(raw) > 4096 || json.Unmarshal(raw, &sample) != nil || len(sample.Q) != 29 {
		return nil
	}
	positions := make([]float64, 29)
	for i, angle := range sample.Q {
		if angle == nil {
			return nil
		}
		positions[i] = *angle
	}
	return measuredJoints(sample.At, positions, 29, now)
}

func snapshotJoints(s twinrobot.SiteRobotSnapshot, now time.Time) *jointPose {
	if s.Disconnected {
		return nil
	}
	return measuredJoints(time.Unix(0, s.JointsAtUnixNanos).UnixMilli(), s.Joints, 12, now)
}

type jointSource struct{ serial, frame, digest string }

// Reuse the authorized stream. Keep only the twelve validated encoder
// angles, bound to this pairing and room, never the LowState packet.
func (r *roomGo2Observations) observeJoints(key jointSource, topic *pb.UnitreeTopicMessage, offset time.Duration) {
	now := time.Now()
	at := time.Unix(0, topic.ReceivedUnixNanos).Add(-offset)
	var observation sitenav.Observations
	if key.frame == "" || key.digest == "" || at.After(now) || len(topic.Data) > 64<<10 ||
		observation.Receive(topic.Topic, topic.Data, topic.Binary, at, now) != nil {
		return
	}
	sample := measuredJoints(at.UnixMilli(), observation.Joints, 12, now)
	if sample == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, j := range r.joints {
		if now.UnixMilli()-j.ObservedAt >= 2000 {
			delete(r.joints, k)
		}
	}
	if r.joints == nil {
		r.joints = make(map[jointSource]*jointPose)
	}
	if prev := r.joints[key]; prev == nil || prev.ObservedAt < sample.ObservedAt {
		r.joints[key] = sample
	}
}

func (r *roomGo2Observations) readJoints(serial, frame, digest string, state twinrobot.SiteRobotSnapshot) *jointPose {
	now := time.Now()
	var best *jointPose
	if strings.EqualFold(state.Frame, frame) {
		best = snapshotJoints(state, now)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, j := range r.joints {
		if key.serial == serial && strings.EqualFold(key.frame, frame) && key.digest == digest &&
			(best == nil || best.ObservedAt < j.ObservedAt) && measuredJoints(j.ObservedAt, j.Positions, 12, now) != nil {
			best = j
		}
	}
	return best
}
