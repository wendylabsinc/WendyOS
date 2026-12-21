package twin

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestTwinRobotModels(t *testing.T) {
	session, _ := testMCPSession(t, &Server{})
	for _, model := range []robotModel{g1Model, go2Model} {
		var all []byte
		for offset := 0; offset < model.Bytes; offset += modelChunkSize {
			args := map[string]any{"sha256": model.SHA256, "offset": offset}
			data := observationMCP(t, session, "twin_model", args)
			if data["offset"] != float64(offset) || data["sha256"] != model.SHA256 || len(data) != 3 {
				t.Fatal("wrong model page")
			}
			part, err := base64.StdEncoding.DecodeString(data["data"].(string))
			if err != nil || len(part) != min(modelChunkSize, model.Bytes-offset) {
				t.Fatal("invalid chunk", err)
			}
			all = append(all, part...)
		}
		if !bytes.HasPrefix(all, []byte("glTF")) || modelDescriptor(all) != model {
			t.Fatal("wrong GLB")
		}
	}
	for _, args := range []map[string]any{
		{"sha256": "../secret", "offset": 0}, {"sha256": g1Model.SHA256, "offset": nil}, {"sha256": g1Model.SHA256, "offset": 1},
		{"sha256": go2Model.SHA256, "offset": modelChunkSize * 2}, {"sha256": go2Model.SHA256, "offset": 0, "path": "/tmp"},
	} {
		r, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: "twin_model", Arguments: args})
		if err == nil && !r.IsError {
			t.Fatal("accepted invalid request", args)
		}
	}
}

func TestTwinRobotJointSamples(t *testing.T) {
	now := time.Now()
	for _, bad := range []string{"null", "99", "true", "{}", "-7"} {
		raw := fmt.Sprintf(`{"observedAt":%d,"positions":[%s%s]}`, now.UnixMilli(), strings.Repeat("0,", 28), bad)
		if g1Joints(json.RawMessage(raw), now) != nil {
			t.Fatal("invalid encoder accepted", bad)
		}
	}
	var r roomGo2Observations
	listen := r.listen("GO2ONE", "room/scan", "digest")
	sample := func(at time.Time, angle float64) {
		data := fmt.Sprintf(`{"topic":"rt/lf/lowstate","data":{"motor_state":[%s{"q":%g}]}}`, strings.Repeat(`{"q":0},`, 11), angle)
		listen(&pb.UnitreeTopicMessage{Topic: sitenav.JointTopic, ReceivedUnixNanos: at.Add(time.Hour).UnixNano(), Data: []byte(data)}, time.Hour)
	}
	sample(now, -1.7)
	sample(now.Add(-100*time.Millisecond), 0)
	sample(now.Add(time.Hour), -2)
	sample(now, 42)
	state := twinrobot.SiteRobotSnapshot{}
	j := r.readJoints("GO2ONE", "room/scan", "digest", state)
	if j == nil || j.ObservedAt != now.UnixMilli() || len(j.Positions) != 12 || j.Positions[11] != -1.7 {
		t.Fatal("wrong angles", j)
	}
	if r.readJoints("OTHER", "room/scan", "digest", state) != nil || r.readJoints("GO2ONE", "room/b", "digest", state) != nil ||
		r.readJoints("GO2ONE", "room/scan", "other", state) != nil {
		t.Fatal("crossed source boundaries")
	}
	if measuredJoints(j.ObservedAt, j.Positions, 12, now.Add(2*time.Second)) != nil {
		t.Fatal("stale encoder sample")
	}
}
