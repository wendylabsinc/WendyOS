package twin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
)

type robotListOnly struct {
	grpc.ClientConnInterface
	offline atomic.Bool
	calls   atomic.Int32
}

func (g *robotListOnly) Invoke(_ context.Context, method string, _ any, out any, _ ...grpc.CallOption) error {
	if method != pb.WendyUnitreeService_ListUnitreePairings_FullMethodName {
		panic("unexpected command or sensor operation: " + method)
	}
	g.calls.Add(1)
	out.(*pb.ListUnitreePairingsResponse).Robots = []*pb.UnitreeRobot{
		{Serial: "GO2ONE", Name: "Atlas", Paired: true, Connected: !g.offline.Load()},
		{Serial: "THIRD", Name: "Unpaired", Connected: true},
	}
	return nil
}

func TestTwinRobotCapabilityMCP(t *testing.T) {
	source := new(robotListOnly)
	server := &Server{Conn: source}
	session, _ := testMCPSession(t, server)
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	schemas := map[string]*jsonschema.Resolved{}
	for _, tool := range tools.Tools {
		if tool.Name == "twin_action" {
			t.Fatal("Generic action advertised for a robot")
		}
		if tool.Name != "twin_snapshot" && tool.Name != "twin_watch" {
			continue
		}
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
			t.Errorf("Missing read-only hints: %v", tool)
		}
		raw, _ := json.Marshal(tool.OutputSchema)
		var schema jsonschema.Schema
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		schemas[tool.Name], err = schema.Resolve(nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(schemas) != 2 || source.calls.Load() != 0 {
		t.Fatal("Expected two passive tools and no initial reads")
	}
	call := func(tool string, args any) robotCatalog {
		t.Helper()
		reply, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: tool, Arguments: args})
		if err != nil || reply.IsError {
			t.Fatalf("Failed %s: %v %v", tool, err, reply)
		}
		if err := schemas[tool].Validate(reply.StructuredContent); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(reply.StructuredContent)
		if strings.Contains(string(b), "GO2ONE") || strings.Contains(string(b), "Unpaired") || strings.Contains(string(b), "navigate") {
			t.Fatalf("Unexpected data: %s", b)
		}
		var catalog robotCatalog
		if err := json.Unmarshal(b, &catalog); err != nil {
			t.Fatal(err)
		}
		if len(catalog.Entities) != 1 || catalog.Schema != 2 || len(catalog.Instance) != 32 || catalog.ObservedAt <= 0 || catalog.Entities[0].ID != "go2-3efb001c462b06c0c3d920b8" {
			t.Fatalf("unexpected catalog: %s", b)
		}
		return catalog
	}
	initial := call("twin_snapshot", nil)
	if initial.Entities[0].Model3D != go2Model || initial.Entities[0].JointPose != nil ||
		!initial.Entities[0].Online || initial.Entities[0].Name != "Atlas" || len(initial.Entities[0].Capabilities) != 1 ||
		initial.Entities[0].Capabilities["status"].Value != "Connected" {
		t.Fatal(initial)
	}
	other := call("twin_watch", robotCursor{Instance: strings.Repeat("0", 32), Revision: initial.Revision})
	if other.Instance != initial.Instance || other.Revision != initial.Revision {
		t.Fatal("unexpected reset revision")
	}
	source.offline.Store(true)
	changed := call("twin_watch", robotCursor{Instance: initial.Instance, Revision: initial.Revision})
	if changed.Entities[0].Online || changed.Revision <= initial.Revision || changed.ObservedAt <= initial.ObservedAt {
		t.Fatal(changed)
	}
	if len(server.robots) != 0 || len(server.observers) != 0 || server.displayTrack != nil || len(server.roomFeeds) != 0 || server.g1Camera != nil {
		t.Error("a read started a robot session or sensor feed")
	}
	for _, request := range []struct {
		name string
		args string
	}{
		{"twin_snapshot", `{"action":"open"}`},
		{"twin_watch", `{"instance":"bad","revision":0}`},
		{"twin_watch", `{"instance":"` + initial.Instance + `","revision":0,"action":"move"}`},
	} {
		r, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: request.name, Arguments: json.RawMessage(request.args)})
		if err == nil && !r.IsError {
			t.Fatalf("accepted %s", request.args)
		}
	}
}

func TestTwinRobotCapabilityCursor(t *testing.T) {
	for _, value := range []string{"-1", "null", "1.1", "9007199254740992", "true", `"0"`} {
		args := fmt.Appendf(nil, `{"instance":"%s","revision":%s}`, strings.Repeat("a", 32), value)
		if _, ok := readRobotCursor(args, true); ok {
			t.Errorf("accepted %s", args)
		}
	}
	for _, args := range []string{`{"instance":"FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF","revision":42}`, `{}`, `null`, `[]`} {
		if _, ok := readRobotCursor([]byte(args), true); ok {
			t.Errorf("accepted %s", args)
		}
	}
}

func TestTwinRobotCapabilityWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		count := 0
		feed := &robotFeed{latest: robotCatalog{Schema: 2, Instance: strings.Repeat("a", 32)}, read: func(ctx context.Context) ([]robotReading, error) {
			count++
			now := time.Now().UnixMilli()
			return []robotReading{{id: "g1-mapper", name: "G1", online: true, status: "Idle", updatedAt: now, positionAt: now, frame: strings.Repeat("c", 64)}}, nil
		}}
		initial, err := feed.readSince(t.Context(), robotCursor{})
		if err != nil {
			t.Fatal(err)
		}
		cursor := robotCursor{Instance: initial.Instance, Revision: initial.Revision}
		start := time.Now()
		results := make(chan robotCatalog, 5)
		for range cap(results) {
			go func() {
				report, err := feed.readSince(t.Context(), cursor)
				if err != nil {
					t.Error(err)
				}
				results <- report
			}()
		}
		for range cap(results) {
			report := <-results
			if report.Revision != cursor.Revision || report.ObservedAt <= initial.ObservedAt || time.Since(start) != 5*time.Second {
				t.Fatal("Timestamp-only updates must wait for the heartbeat", report)
			}
		}
		if count > 18 {
			t.Fatal("Each subscription opened an independent sampler", count)
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := feed.readSince(canceled, cursor); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled read: %v", err)
		}
		before := count
		time.Sleep(time.Second)
		if count != before {
			t.Fatal("sampler outlived its readers")
		}
	})
}

func TestTwinRobotCapabilityExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		expires := start.Add(40 * time.Millisecond).UnixMilli()
		feed := &robotFeed{latest: robotCatalog{Schema: 2, Instance: strings.Repeat("a", 32)}, read: func(context.Context) ([]robotReading, error) {
			// A stalled sensor keeps returning the same measurement.
			row := robotReading{id: "g1-mapper", name: "G1", online: true, status: "Idle"}
			row.position(strings.Repeat("d", 64), roomGo2Pose{}, start.UnixMilli(), expires)
			go2 := row
			go2.id, go2.name = "go2-test", "Go2"
			return []robotReading{row, go2}, nil
		}}
		initial, err := feed.readSince(t.Context(), robotCursor{})
		if err != nil {
			t.Fatal(err)
		}
		report, err := feed.readSince(t.Context(), robotCursor{Instance: initial.Instance, Revision: initial.Revision})
		if err != nil || report.ObservedAt != expires || report.Revision != initial.Revision+1 {
			t.Fatalf("missed observation expiry: %+v %v", report, err)
		}
		if report.Entities[0].Online || !report.Entities[1].Online || report.Entities[0].UpdatedAt != nil {
			t.Fatal("G1 needs live mapper observations, Go2 connectivity comes from the pairing service")
		}
		for i, row := range report.Entities {
			if len(row.Capabilities) != 1 || len(initial.Entities[i].Capabilities) != 6 {
				t.Fatal("expected a pose only on the initial snapshot")
			}
		}
	})
}
