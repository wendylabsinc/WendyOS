package twin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type gestureAction struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Group   string `json:"group"`
	Enabled bool   `json:"enabled"`
	Reason  string `json:"reason,omitempty"`
}

type gestureDescription struct {
	Instance   string          `json:"instance"`
	Entity     string          `json:"entity"`
	ObservedAt int64           `json:"observedAt"`
	Actions    []gestureAction `json:"actions"`
}

type gestureRequest struct {
	Instance   string `json:"instance"`
	Entity     string `json:"entity"`
	ObservedAt int64  `json:"observedAt"`
	Action     string `json:"action"`
	RequestID  string `json:"requestId"`
	Confirmed  bool   `json:"confirmed"`
}

type gestureReceipt struct {
	Entity    string `json:"entity"`
	Action    string `json:"action"`
	RequestID string `json:"requestId"`
	Status    string `json:"status"`
}

// The pinned agent contract predates Sit. Use its wire value only after
// the gateway advertises support for guarded gestures on this pairing.
const go2SitCommand pb.UnitreeCommand = 9

var go2Gestures = [...]struct {
	id, name string
	command  pb.UnitreeCommand
}{
	{"sit", "Sit", go2SitCommand},
	{"wave", "Wave", pb.UnitreeCommand_UNITREE_COMMAND_HELLO},
	{"lie_down", "Lie Down", pb.UnitreeCommand_UNITREE_COMMAND_LIE_DOWN},
}

type gesturePair struct {
	serial             string
	connected, guarded bool
}

// No support probing by sending commands. Old agents can cancel a movement
// lease before recognizing an unknown command. The first agent advertising
// Sit as 9 also enforces exclusion between movement and all three gestures.
func (s *Server) gesturePair(ctx context.Context, entity string) (gesturePair, error) {
	var pair gesturePair
	if s.Conn == nil {
		return pair, errors.New("The robot gateway is unavailable.")
	}
	lookup, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var header metadata.MD
	list, err := pb.NewWendyUnitreeServiceClient(s.Conn).ListUnitreePairings(lookup, &pb.ListUnitreePairingsRequest{}, grpc.Header(&header))
	if err != nil {
		return pair, errors.New("The gateway could not verify the paired robot.")
	}
	for _, robot := range list.GetRobots() {
		serial := robot.GetSerial()
		if !unitree.ValidSerial(serial) || go2Entity(serial) != entity {
			continue
		}
		if pair.serial != "" || !robot.GetPaired() {
			return gesturePair{}, errors.New("The robot pairing is missing or ambiguous.")
		}
		pair = gesturePair{
			serial: serial, connected: robot.GetConnected(),
			guarded: slices.Equal(header.Get("wendy-unitree-sit-command"), []string{strconv.Itoa(int(go2SitCommand))}),
		}
	}
	if pair.serial == "" {
		return pair, errors.New("The robot is no longer paired here.")
	}
	return pair, nil
}

type gestureOffer struct {
	observedAt int64
	pair       gesturePair
	expires    time.Time
}

// Only the application instance that issued the description may consume it.
// Accept at most one action for each offer. Keep request IDs until restart,
// including unknown outcomes. No RPC, including Stop, runs under this lock.
type gestureCatalog struct {
	server   *Server
	instance string
	mu       sync.Mutex
	last     int64
	offers   map[string]gestureOffer
	used     map[string]bool
}

func (g *gestureCatalog) describe(ctx context.Context, entity string) (gestureDescription, error) {
	pair, err := g.server.gesturePair(ctx, entity)
	if err != nil {
		return gestureDescription{}, err
	}
	var blocked string
	switch {
	case !pair.connected:
		blocked = "The paired Go2 is disconnected."
	case !pair.guarded:
		blocked = "Update the gateway agent to enable guarded gestures."
	case !g.server.gestureIdle(pair.serial, false):
		blocked = "Release the robot controller and wait for Go2 to be idle."
	}
	desc := gestureDescription{Instance: g.instance, Entity: entity}
	for _, action := range go2Gestures {
		desc.Actions = append(desc.Actions, gestureAction{action.id, action.name, "Gestures", blocked == "", blocked})
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	g.last = max(g.last+1, now.UnixMilli())
	desc.ObservedAt = g.last
	// A refreshed menu replaces its own old offer, even when now unavailable.
	delete(g.offers, entity)
	if blocked == "" {
		for id, offer := range g.offers {
			if !now.Before(offer.expires) {
				delete(g.offers, id)
			}
		}
		if len(g.offers) >= 64 || len(g.used) >= 4096 {
			return gestureDescription{}, errors.New("The robot gesture history is full.")
		}
		g.offers[entity] = gestureOffer{desc.ObservedAt, pair, now.Add(25 * time.Second)}
	}
	return desc, nil
}

func (g *gestureCatalog) claim(q gestureRequest) (gestureOffer, pb.UnitreeCommand, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	offer, ok := g.offers[q.Entity]
	if !ok || q.Instance != g.instance || !q.Confirmed || q.ObservedAt != offer.observedAt ||
		!time.Now().Before(offer.expires) || g.used[q.RequestID] || len(g.used) >= 4096 {
		return gestureOffer{}, 0, false
	}
	for _, action := range go2Gestures {
		if action.id == q.Action && offer.pair.guarded {
			delete(g.offers, q.Entity)
			g.used[q.RequestID] = true
			return offer, action.command, true
		}
	}
	return gestureOffer{}, 0, false
}

// Require exact field names and one value per field for a physical request.
// Go's default JSON decoder accepts case variants and duplicate names.
func gestureInput(raw json.RawMessage, out any, fields ...string) bool {
	if len(raw) > 1024 || !json.Valid(raw) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if start, _ := d.Token(); start != json.Delim('{') {
		return false
	}
	for d.More() {
		name, _ := d.Token()
		key, ok := name.(string)
		index := slices.Index(fields, key)
		if !ok || index < 0 || d.Decode(new(json.RawMessage)) != nil {
			return false
		}
		fields = slices.Delete(fields, index, index+1)
	}
	return len(fields) == 0 && json.Unmarshal(raw, out) == nil
}

func gestureSuccess(value any) *mcp.CallToolResult {
	raw, err := json.Marshal(value)
	if err != nil {
		return actionResult(500, "Invalid gesture result.", "invalid_result")
	}
	return actionResult(200, string(raw), "")
}

func (s *Server) addGestureTools(protocol *mcpserver.MCPServer, instance string) {
	catalog := &gestureCatalog{server: s, instance: instance, offers: make(map[string]gestureOffer), used: make(map[string]bool)}
	describe := mcp.NewTool("twin_describe", mcp.WithDescription("Read the available gestures of a paired Go2 entity without acquiring control."),
		mcp.WithReadOnlyHintAnnotation(true), mcp.WithIdempotentHintAnnotation(true), mcp.WithDestructiveHintAnnotation(false),
		mcp.WithRawInputSchema(json.RawMessage(`{"type":"object","properties":{"entity":{"type":"string","pattern":"^go2-[0-9a-f]{24}$"}},"required":["entity"],"additionalProperties":false}`)),
		mcp.WithRawOutputSchema(actionOutputSchema([]any{gestureDescription{}})))
	protocol.AddTool(describe, func(ctx context.Context, call mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var q struct {
			Entity string `json:"entity"`
		}
		if !gestureInput(call.Params.RawArguments, &q, "entity") || len(q.Entity) != 28 {
			return actionResult(400, "Choose a paired Go2 entity.", "invalid_argument"), nil
		}
		desc, err := catalog.describe(ctx, q.Entity)
		if err != nil {
			return actionResult(409, err.Error(), "unavailable"), nil
		}
		return gestureSuccess(desc), nil
	})
	invoke := mcp.NewTool("twin_invoke", mcp.WithDescription("Perform one physical Go2 gesture. Require current human confirmation of the displayed robot and gesture, a description less than 25 seconds old and a new UUID v4. Never retry automatically."),
		mcp.WithReadOnlyHintAnnotation(false), mcp.WithIdempotentHintAnnotation(false), mcp.WithDestructiveHintAnnotation(true),
		mcp.WithRawInputSchema(json.RawMessage(`{"type":"object","properties":{"entity":{"type":"string","pattern":"^go2-[0-9a-f]{24}$"},"instance":{"type":"string","pattern":"^[0-9a-f]{32}$"},"action":{"type":"string","enum":["sit","wave","lie_down"]},"observedAt":{"type":"integer","minimum":1},"confirmed":{"type":"boolean","const":true},"requestId":{"type":"string","format":"uuid"}},"required":["entity","instance","action","observedAt","confirmed","requestId"],"additionalProperties":false}`)),
		mcp.WithRawOutputSchema(actionOutputSchema([]any{gestureReceipt{}})))
	protocol.AddTool(invoke, func(ctx context.Context, call mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var q gestureRequest
		if !gestureInput(call.Params.RawArguments, &q, "instance", "entity", "observedAt", "action", "requestId", "confirmed") || !q.Confirmed {
			return actionResult(400, "Confirm the exact robot gesture in Bridge.", "invalid_argument"), nil
		}
		id, err := uuid.Parse(q.RequestID)
		if err != nil || id.String() != q.RequestID || id.Version() != 4 || id.Variant() != uuid.RFC4122 {
			return actionResult(400, "Choose a new request ID.", "invalid_argument"), nil
		}
		offer, command, ok := catalog.claim(q)
		if !ok {
			return actionResult(409, "This gesture is unavailable, expired or already used. Refresh before confirming.", "stale_gesture"), nil
		}
		if failure := s.invokeGesture(ctx, q, offer, command); failure != nil {
			return failure, nil
		}
		return gestureSuccess(gestureReceipt{q.Entity, q.Action, q.RequestID, "acknowledged"}), nil
	})
}
