package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wendylabsinc/wendy/go/internal/twin"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func recallGateway(t *testing.T, store *twin.Store) func(map[string]string) string {
	t.Helper()
	server := httptest.NewServer((&twin.Server{Store: store}).ActionMCPHandler())
	t.Cleanup(server.Close)
	client := sdk.NewClient(&sdk.Implementation{Name: "chat-recall-test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &sdk.StreamableClientTransport{Endpoint: server.URL, DisableStandaloneSSE: true}, &sdk.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return func(args map[string]string) string {
		t.Helper()
		result, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: "robot_command", Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if result.IsError || result.Meta["httpStatus"] != float64(200) || len(result.Content) != 1 {
			t.Fatal(result)
		}
		return result.Content[0].(*sdk.TextContent).Text
	}
}

// Replay real detector boxes over simulated scans, close and reopen the room
// store, then ask the device-control engine through the twin's MCP server.
func TestHistoricalQuestionsAcrossTenSetups(t *testing.T) {
	var setups []struct {
		Boxes                [][4]float64
		Points               [][3]float64
		Origin, Center, Half [2]float64
		Yaw                  float64
	}
	data, err := os.ReadFile("../../twinrobot/testdata/recall-setups.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &setups); err != nil || len(setups) != 10 {
		t.Fatal("fixture", len(setups), err)
	}
	dir := t.TempDir()
	store, err := twin.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"office", "kitchen", "studio", "workshop", "library", "garage", "hall", "classroom", "stockroom", "lab"}
	coordinates := map[string]string{}
	for i, row := range setups {
		var points []sitenav.Vertex
		for _, p := range row.Points {
			points = append(points, sitenav.Vertex{X: p[0], Y: p[1], Z: p[2]})
		}
		if len(row.Boxes) != 1 {
			t.Fatalf("%s has %d candidates", names[i], len(row.Boxes))
		}
		pose := sitenav.Pose{Position: sitenav.Point{X: row.Origin[0], Y: row.Origin[1]}, Yaw: row.Yaw, Height: .34}
		point, _, err := twinrobot.RecordedObjectSurface(points, pose, row.Boxes[0])
		if err != nil {
			t.Fatal(names[i], err)
		}
		dx := math.Abs(point.X-row.Center[0]) - row.Half[0]
		dy := math.Abs(point.Y-row.Center[1]) - row.Half[1]
		if math.Abs(math.Hypot(max(dx, 0), max(dy, 0))+min(max(dx, dy), 0)) > .12 {
			t.Fatalf("%s: point off target: %+v", names[i], point)
		}
		room, err := store.Put(twin.Room{Site: twin.Site{Version: 1, Name: names[i], ID: uuid.NewString(), ModelRevision: uuid.NewString(), MetresPerModelUnit: 1}})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SaveObject(room.Site.ID+"/"+room.Site.ModelRevision, "tan cardboard box on the floor", twin.RoomObject{X: point.X, Z: -point.Y, SeenUnix: 1700000000 + int64(i)}); err != nil {
			t.Fatal(err)
		}
		coordinates[names[i]] = fmt.Sprintf("x %.2f m, z %.2f m", point.X, -point.Y)
	}
	store, err = twin.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	gateway := recallGateway(t, store)
	tool := Tool{Name: "robot_recall_object", Parameters: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"room":{"type":"string"},"serial":{"type":"string"}},"required":["query"],"additionalProperties":false}`)}
	executor := &commandMetadataExecutor{engineTestExecutor: &engineTestExecutor{tools: []Tool{tool}}}
	executor.runResult = func(_ context.Context, c ToolCall) (ToolResult, error) {
		if c.Name != tool.Name {
			t.Fatalf("unexpected tool %s", c.Name)
		}
		var q objectRecallQuestion
		if err := json.Unmarshal(c.Arguments, &q); err != nil {
			t.Fatal(err)
		}
		text := gateway(map[string]string{"action": "recall_object", "query": q.Query, "destination": q.Room, "serial": "test-go2"})
		return ToolResult{Text: text, RobotSerial: "test-go2"}, nil
	}
	provider := engineTestProvider(func(context.Context, []Message, []Tool, func(string)) (Message, error) {
		t.Fatal("historical question went to the model")
		return Message{}, nil
	})
	e := NewEngine(provider, executor, "")
	enableObjectWorkflow(e)
	ask := func(prompt string) string {
		t.Helper()
		if err := e.Turn(t.Context(), prompt, nil, nil); err != nil {
			t.Fatal(err)
		}
		messages := e.Messages()
		result := messages[len(messages)-1].Content
		t.Logf("%s\n%s", prompt, result)
		return result
	}
	questions := []string{"Where did you last see the tan cardboard box in the %s?", "Where was the box last seen in the %s?", "Do you remember seeing it in the %s?", "When did you last see it in the %s?", "Did you see the box in the %s?", "Have you ever seen the tan cardboard box in the %s?"}
	for i, name := range names {
		answer := ask(fmt.Sprintf(questions[i%len(questions)], name))
		timestamp := time.Unix(1700000000+int64(i), 0).UTC().Format(time.RFC3339)
		if !strings.Contains(answer, "in "+name+" at "+timestamp) || !strings.Contains(answer, coordinates[name]) {
			t.Fatal(answer)
		}
	}
	if answer := ask("Where did you last see it?"); !strings.Contains(answer, "in lab at") || !strings.Contains(answer, "10 saved room maps") {
		t.Fatal(answer)
	}
	if answer := ask("Where did you last see the blue chair?"); !strings.Contains(answer, "no saved sighting") {
		t.Fatal(answer)
	}
}
