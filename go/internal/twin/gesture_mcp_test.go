package twin

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	v1 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// Full serial-bound RPCs through the entitled tool handler and an in-memory
// agent. No controller, video, LiDAR, physical device or network peer.
type gestureAgent struct {
	pb.UnimplementedWendyUnitreeRobotServiceServer
	pb.UnimplementedWendyUnitreeServiceServer
	v1.UnimplementedWendyContainerServiceServer
	unsupported, duplicate, offline, moving, stale, hot, lost, slow, silent atomic.Bool
	streams                                                                 atomic.Int32
	commands                                                                chan *pb.UnitreeCommandRequest
}

func (a *gestureAgent) ListUnitreePairings(ctx context.Context, _ *pb.ListUnitreePairingsRequest) (*pb.ListUnitreePairingsResponse, error) {
	header := "9"
	if a.unsupported.Load() {
		header = "7"
	}
	if err := grpc.SetHeader(ctx, metadata.Pairs("wendy-unitree-sit-command", header)); err != nil {
		return nil, err
	}
	robots := []*pb.UnitreeRobot{
		{Serial: "OTHER", Paired: true, Connected: true, Name: "Same name"},
		{Serial: "GO2ONE", Paired: true, Connected: !a.offline.Load(), Name: "Same name"},
	}
	if a.duplicate.Load() {
		robots = append(robots, robots[1])
	}
	return &pb.ListUnitreePairingsResponse{Robots: robots}, nil
}

func (a *gestureAgent) GetResourceStats(context.Context, *v1.GetResourceStatsRequest) (*v1.GetResourceStatsResponse, error) {
	host := &v1.HostStats{}
	for _, name := range []string{"cpu-thermal", "gpu-thermal", "tj-thermal", "soc0-thermal", "soc1-thermal", "soc2-thermal"} {
		host.ThermalZones = append(host.ThermalZones, &v1.ThermalZone{Name: name, TempC: 45})
	}
	return &v1.GetResourceStatsResponse{Host: host}, nil
}

func (a *gestureAgent) Stream(req *pb.UnitreeStreamRequest, stream grpc.ServerStreamingServer[pb.UnitreeStreamMessage]) error {
	a.streams.Add(1)
	if a.silent.Load() {
		<-stream.Context().Done()
		return stream.Context().Err()
	}
	if req.Serial != "GO2ONE" || req.Video || len(req.Topics) == 0 {
		return status.Error(codes.InvalidArgument, "unexpected sensor source")
	}
	send := func(p *pb.UnitreeTopicMessage) error {
		return stream.Send(&pb.UnitreeStreamMessage{Kind: &pb.UnitreeStreamMessage_Topic{Topic: p}})
	}
	ticker := time.NewTicker(35 * time.Millisecond)
	defer ticker.Stop()
	for i := 1; ; i++ {
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case at := <-ticker.C:
			if len(req.Topics) == 1 && req.Topics[0] == sitenav.PoseTopic {
				velocity := 0.0
				if a.moving.Load() {
					velocity = .2
				}
				if a.stale.Load() {
					at = at.Add(-time.Minute)
				}
				if err := send(stationaryTestMotion(at, velocity, 0)); err != nil {
					return err
				}
				continue
			}
			if strings.Join(req.Topics, ",") != bridgeLowstate+","+bridgeFullLowstate+","+sitenav.PoseTopic {
				return status.Error(codes.InvalidArgument, "unexpected sensor topics")
			}
			if a.slow.Load() && i%26 != 0 {
				continue // Two tickless lowstate packets, 910 ms apart.
			}
			temp := 35
			if a.hot.Load() {
				temp = 70
			}
			roll := float64(i) / 1000
			if err := send(&pb.UnitreeTopicMessage{Topic: bridgeLowstate, Data: compactTemperature(roll, temp), ReceivedUnixNanos: at.UnixNano()}); err != nil {
				return err
			}
			if err := send(&pb.UnitreeTopicMessage{Topic: sitenav.PoseTopic, Data: sportPose(roll, at), ReceivedUnixNanos: at.UnixNano()}); err != nil {
				return err
			}
		}
	}
}

func (a *gestureAgent) Command(_ context.Context, req *pb.UnitreeCommandRequest) (*pb.UnitreeCommandResponse, error) {
	a.commands <- req
	if a.lost.Load() {
		return nil, status.Error(codes.Unavailable, "lost acknowledgment")
	}
	return &pb.UnitreeCommandResponse{}, nil
}

func gestureFixture(t *testing.T) (*Server, *gestureAgent, *sdk.ClientSession) {
	t.Helper()
	t.Setenv("BRIDGE_GO2_SINGLE_BODY_SERIAL", "GO2ONE")
	agent := &gestureAgent{commands: make(chan *pb.UnitreeCommandRequest, 32)}
	listener := bufconn.Listen(1 << 20)
	rpc := grpc.NewServer()
	pb.RegisterWendyUnitreeServiceServer(rpc, agent)
	pb.RegisterWendyUnitreeRobotServiceServer(rpc, agent)
	v1.RegisterWendyContainerServiceServer(rpc, agent)
	go func() { _ = rpc.Serve(listener) }()
	t.Cleanup(rpc.Stop)
	conn, err := grpc.NewClient("passthrough:///agent", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	s := &Server{Conn: conn, Context: t.Context()}
	session, _ := testMCPSession(t, s)
	return s, agent, session
}

func gestureCall(t *testing.T, session *sdk.ClientSession, name string, args any, wantError string, result any) {
	t.Helper()
	reply, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(reply.StructuredContent)
	var envelope struct {
		OK     bool
		Result json.RawMessage
		Error  struct{ Code string }
	}
	if json.Unmarshal(data, &envelope) != nil || strings.Contains(string(data), "GO2ONE") || reply.IsError != (wantError != "") || envelope.OK == reply.IsError || envelope.Error.Code != wantError {
		t.Fatalf("%s expected error %q, got %s", name, wantError, data)
	}
	if result != nil {
		if err := json.Unmarshal(envelope.Result, result); err != nil {
			t.Fatal(err)
		}
	}
}

func readGestures(t *testing.T, session *sdk.ClientSession) gestureDescription {
	t.Helper()
	var d gestureDescription
	gestureCall(t, session, "twin_describe", map[string]string{"entity": go2Entity("GO2ONE")}, "", &d)
	if len(d.Actions) != 3 || d.Entity != go2Entity("GO2ONE") || len(d.Instance) != 32 || d.ObservedAt <= 0 {
		t.Fatal(d)
	}
	return d
}

func gestureArgs(d gestureDescription, action string) gestureRequest {
	return gestureRequest{d.Instance, d.Entity, d.ObservedAt, action, uuid.NewString(), true}
}

func TestGestureMCPPairedIdleRobot(t *testing.T) {
	s, agent, client := gestureFixture(t)
	tools, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name != "twin_describe" && tool.Name != "twin_invoke" {
			continue
		}
		if tool.Annotations == nil || tool.Annotations.ReadOnlyHint != (tool.Name == "twin_describe") || tool.Annotations.IdempotentHint != (tool.Name == "twin_describe") {
			t.Fatal(tool.Name, tool.Annotations)
		}
		raw, _ := json.Marshal(tool.OutputSchema)
		var schema jsonschema.Schema
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		if _, err := schema.Resolve(nil); err != nil {
			t.Fatal(err)
		}
	}
	initial := readGestures(t, client)
	if agent.streams.Load() != 0 || len(agent.commands) != 0 {
		t.Fatal("Reading the menu contacted the robot")
	}
	for i, spec := range []struct {
		id, name string
		cmd      pb.UnitreeCommand
	}{{"sit", "Sit", 9}, {"wave", "Wave", 5}, {"lie_down", "Lie Down", 4}} {
		a := initial.Actions[i]
		if a.ID != spec.id || a.Name != spec.name || a.Group != "Gestures" || !a.Enabled || a.Reason != "" {
			t.Fatal(a)
		}
		agent.slow.Store(spec.id == "sit")
		q := gestureArgs(readGestures(t, client), spec.id)
		var receipt gestureReceipt
		gestureCall(t, client, "twin_invoke", q, "", &receipt)
		if receipt != (gestureReceipt{q.Entity, q.Action, q.RequestID, "acknowledged"}) {
			t.Fatal(receipt)
		}
		req := <-agent.commands
		if req.Serial != "GO2ONE" || req.Command != spec.cmd || req.Forward != 0 || req.Yaw != 0 || req.Lateral != 0 || req.ObstacleAvoidanceEnabled {
			t.Fatal(req)
		}
		gestureCall(t, client, "twin_invoke", q, "stale_gesture", nil)
	}
	if len(s.robots) != 0 || len(s.observers) != 0 || len(agent.commands) != 0 || len(s.commandSetups) != 0 {
		t.Fatal("unexpected controller, preparation, or repeated command")
	}
}

func TestGestureMCPRejectsReplaysAndUnavailableRobot(t *testing.T) {
	s, agent, client := gestureFixture(t)
	q := gestureArgs(readGestures(t, client), "sit")
	for _, change := range []func(*gestureRequest){
		func(q *gestureRequest) { q.Action = "move" },
		func(q *gestureRequest) { q.Entity = go2Entity("OTHER") },
		func(q *gestureRequest) { q.Instance = strings.Repeat("a", 32) },
		func(q *gestureRequest) { q.ObservedAt-- },
	} {
		copy := q
		change(&copy)
		gestureCall(t, client, "twin_invoke", copy, "stale_gesture", nil)
	}
	for _, field := range []string{`"action":"wave"`, `"Confirmed":true`, `"serial":"OTHER"`, `"forward":1`} {
		raw, _ := json.Marshal(q)
		if gestureInput([]byte(string(raw[:len(raw)-1])+","+field+"}"), new(gestureRequest), "instance", "entity", "observedAt", "action", "requestId", "confirmed") {
			t.Fatal("accepted", field)
		}
	}
	q.Confirmed = false
	gestureCall(t, client, "twin_invoke", q, "invalid_argument", nil)
	q.Confirmed = true
	agent.unsupported.Store(true)
	gestureCall(t, client, "twin_invoke", q, "unavailable", nil)
	old := readGestures(t, client)
	if old.Actions[0].Enabled || old.Actions[0].Reason == "" {
		t.Fatal("alias for legacy command accepted")
	}
	gestureCall(t, client, "twin_invoke", gestureArgs(old, "sit"), "stale_gesture", nil)
	agent.unsupported.Store(false)
	q = gestureArgs(readGestures(t, client), "wave")
	agent.offline.Store(true)
	gestureCall(t, client, "twin_invoke", q, "unavailable", nil)
	for _, a := range readGestures(t, client).Actions {
		if a.Enabled || a.Reason == "" {
			t.Fatal(a)
		}
	}
	agent.offline.Store(false)
	agent.duplicate.Store(true)
	gestureCall(t, client, "twin_describe", map[string]string{"entity": q.Entity}, "unavailable", nil)
	agent.duplicate.Store(false)
	s.robots["operator"] = &robotSession{serial: "GO2ONE"}
	if readGestures(t, client).Actions[1].Enabled {
		t.Fatal("an operator owns the controller")
	}
	delete(s.robots, "operator")
	if agent.streams.Load() != 0 || len(agent.commands) != 0 {
		t.Fatal("unsafe request reached robot")
	}
}

func TestGestureMCPStationaryChecksAndLostAck(t *testing.T) {
	_, agent, client := gestureFixture(t)
	for _, bad := range []*atomic.Bool{&agent.stale, &agent.moving, &agent.hot} {
		bad.Store(true)
		gestureCall(t, client, "twin_invoke", gestureArgs(readGestures(t, client), "wave"), "not_ready", nil)
		bad.Store(false)
	}
	if len(agent.commands) != 0 {
		t.Fatal("unsafe command sent")
	}
	agent.lost.Store(true)
	q := gestureArgs(readGestures(t, client), "wave")
	gestureCall(t, client, "twin_invoke", q, "outcome_unknown", nil)
	gestureCall(t, client, "twin_invoke", q, "stale_gesture", nil)
	q.ObservedAt = readGestures(t, client).ObservedAt
	gestureCall(t, client, "twin_invoke", q, "stale_gesture", nil)
	if len(agent.commands) != 1 {
		t.Fatal("retried a command after the response was lost")
	}
}

func TestGestureMCPConcurrencyAndStop(t *testing.T) {
	s, agent, client := gestureFixture(t)
	d := readGestures(t, client)
	agent.silent.Store(true)
	q := gestureArgs(d, "wave")
	// A second operator can request Stop while the sensor preflight is running.
	done := make(chan error, 1)
	go func() {
		reply, err := client.CallTool(t.Context(), &sdk.CallToolParams{Name: "twin_invoke", Arguments: q})
		if err == nil && !reply.IsError {
			err = errors.New("gesture started after Stop")
		}
		done <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for agent.streams.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("gesture did not reach preflight")
		}
		time.Sleep(time.Millisecond)
	}
	if readGestures(t, client).Actions[1].Enabled {
		t.Fatal("gesture offered while another invocation is active")
	}
	gestureCall(t, client, "twin_invoke", gestureArgs(d, "sit"), "stale_gesture", nil)
	if _, release := s.beginCommandSetup(t.Context(), "GO2ONE", false); release != nil {
		release()
		t.Fatal("another controller started during gesture")
	}
	if _, release := s.beginCommandSetup(t.Context(), "GO2ONE", true); release != nil {
		release()
		t.Fatal("second simultaneous gesture accepted")
	}
	// Without a controller, Stop reports it could not confirm a physical stop.
	// It still cancels the gesture setup.
	stop, err := client.CallTool(t.Context(), &sdk.CallToolParams{Name: "robot_command", Arguments: map[string]string{"action": "stop", "serial": "GO2ONE", "request_id": "stop-gesture"}})
	if err != nil || !stop.IsError || !strings.Contains(stop.Content[0].(*sdk.TextContent).Text, "Pending command startup canceled") {
		t.Fatal(stop, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Stop could not interrupt gesture startup")
	}
	if len(agent.commands) != 0 || !readGestures(t, client).Actions[1].Enabled {
		t.Fatal("unexpected action or leaked gesture reservation")
	}
}

func TestGestureOfferSingleUseAndExpiry(t *testing.T) {
	q := gestureRequest{Instance: "current", Entity: go2Entity("GO2ONE"), ObservedAt: 1234, Action: "wave", Confirmed: true, RequestID: uuid.NewString()}
	offer := gestureOffer{q.ObservedAt, gesturePair{serial: "GO2ONE", connected: true, guarded: true}, time.Now().Add(-time.Millisecond)}
	catalog := &gestureCatalog{instance: q.Instance, offers: map[string]gestureOffer{q.Entity: offer}, used: map[string]bool{}}
	if _, _, ok := catalog.claim(q); ok {
		t.Fatal("expired gesture accepted")
	}
	offer.expires = time.Now().Add(time.Second)
	catalog.offers[q.Entity] = offer
	var accepted atomic.Int32
	var group sync.WaitGroup
	for range 20 {
		group.Go(func() {
			copy := q
			copy.RequestID = uuid.NewString()
			if _, _, ok := catalog.claim(copy); ok {
				accepted.Add(1)
			}
		})
	}
	group.Wait()
	if accepted.Load() != 1 {
		t.Fatal("one description claimed", accepted.Load(), "times")
	}
}

func TestGestureBlockedByActiveObserver(t *testing.T) {
	robot := &taskRobot{}
	session := &robotSession{serial: "GO2ONE", robot: robot}
	s := &Server{observers: map[string]*robotSession{session.serial: session}}
	idle := func() bool { return s.gestureIdle(session.serial, false) }
	if !idle() {
		t.Fatal("an idle observer should not block gestures")
	}
	robot.state.Moving = true
	if idle() {
		t.Fatal("active route accepted")
	}
	robot.state.Moving = false
	robot.state.StopUnconfirmed = true
	if idle() {
		t.Fatal("unconfirmed stop accepted")
	}
	robot.state.StopUnconfirmed = false
	session.tasks = &robotTaskRun{done: make(chan struct{})}
	if idle() {
		t.Fatal("task still running")
	}
	close(session.tasks.done)
	if !idle() {
		t.Fatal("completed task blocked gestures")
	}
	_, release := s.beginCommandSetup(t.Context(), session.serial, false)
	defer release()
	if _, finish := s.beginCommandSetup(t.Context(), session.serial, true); finish != nil {
		finish()
		t.Fatal("in-flight motion did not block gesture")
	}
}
