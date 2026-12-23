package commands

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func testROS2Graph() *agentpbv2.GetROS2GraphResponse {
	return &agentpbv2.GetROS2GraphResponse{
		Nodes: []*agentpbv2.ROS2Node{
			{Name: "lidar_driver", Namespace: "/"},
			{Name: "slam_node", Namespace: "/"},
			{Name: "idle_node", Namespace: "/"},
		},
		Publishes: []*agentpbv2.GetROS2GraphResponse_Edge{
			{Node: "/lidar_driver", Topic: "/scan"},
			{Node: "/lidar_driver", Topic: "/rosout"},
			{Node: "/slam_node", Topic: "/map"},
		},
		Subscribes: []*agentpbv2.GetROS2GraphResponse_Edge{
			{Node: "/slam_node", Topic: "/scan"},
			{Node: "/slam_node", Topic: "/parameter_events"},
		},
	}
}

func TestRenderROS2GraphASCII(t *testing.T) {
	out := renderROS2GraphASCII(testROS2Graph())
	if !strings.Contains(out, "[/lidar_driver] ──/scan──▶ [/slam_node]") {
		t.Errorf("missing scan edge in:\n%s", out)
	}
	if !strings.Contains(out, "[/slam_node] ──/map──▶ (no subscribers)") {
		t.Errorf("missing dangling map edge in:\n%s", out)
	}
	if strings.Contains(out, "/rosout") || strings.Contains(out, "/parameter_events") {
		t.Errorf("infrastructure topics must be hidden:\n%s", out)
	}
	if !strings.Contains(out, "[/idle_node]") || !strings.Contains(out, "Isolated nodes") {
		t.Errorf("isolated node missing:\n%s", out)
	}
}

func TestRenderROS2GraphASCII_Empty(t *testing.T) {
	out := renderROS2GraphASCII(&agentpbv2.GetROS2GraphResponse{})
	if !strings.Contains(out, "No ROS 2 nodes") {
		t.Errorf("empty graph output = %q", out)
	}
}

func TestRenderROS2GraphDOT(t *testing.T) {
	out := renderROS2GraphDOT(testROS2Graph())
	if !strings.HasPrefix(out, "digraph ros2 {") || !strings.HasSuffix(strings.TrimSpace(out), "}") {
		t.Errorf("not valid DOT shape:\n%s", out)
	}
	if !strings.Contains(out, `"/lidar_driver" -> "/slam_node" [label="/scan"];`) {
		t.Errorf("missing edge in:\n%s", out)
	}
	if !strings.Contains(out, `"/idle_node";`) {
		t.Errorf("missing node declaration in:\n%s", out)
	}
}

func testROS2GraphMixedRMW() *agentpbv2.GetROS2GraphResponse {
	return &agentpbv2.GetROS2GraphResponse{
		Nodes: []*agentpbv2.ROS2Node{
			{Name: "talker", Namespace: "/", Rmw: "rmw_cyclonedds_cpp"},
			{Name: "listener", Namespace: "/", Rmw: "rmw_cyclonedds_cpp"},
			{Name: "talker", Namespace: "/", Rmw: "rmw_fastrtps_cpp"},
			{Name: "listener", Namespace: "/", Rmw: "rmw_fastrtps_cpp"},
		},
		Publishes: []*agentpbv2.GetROS2GraphResponse_Edge{
			{Node: "/talker", Topic: "/chatter", Rmw: "rmw_cyclonedds_cpp"},
			{Node: "/talker", Topic: "/chatter", Rmw: "rmw_fastrtps_cpp"},
		},
		Subscribes: []*agentpbv2.GetROS2GraphResponse_Edge{
			{Node: "/listener", Topic: "/chatter", Rmw: "rmw_cyclonedds_cpp"},
			{Node: "/listener", Topic: "/chatter", Rmw: "rmw_fastrtps_cpp"},
		},
	}
}

func TestRenderROS2GraphASCII_NoCrossRMWEdges(t *testing.T) {
	out := renderROS2GraphASCII(testROS2GraphMixedRMW())
	// same-RMW edges present
	if !strings.Contains(out, "[/talker [cyclonedds]] ──/chatter──▶ [/listener [cyclonedds]]") {
		t.Errorf("missing cyclonedds edge:\n%s", out)
	}
	if !strings.Contains(out, "[/talker [fastrtps]] ──/chatter──▶ [/listener [fastrtps]]") {
		t.Errorf("missing fastrtps edge:\n%s", out)
	}
	// cross-RMW edges must NOT appear
	if strings.Contains(out, "[/talker [cyclonedds]] ──/chatter──▶ [/listener [fastrtps]]") ||
		strings.Contains(out, "[/talker [fastrtps]] ──/chatter──▶ [/listener [cyclonedds]]") {
		t.Errorf("cross-RMW edge drawn (WDY-1712):\n%s", out)
	}
}

func TestRenderROS2GraphDOT_NoCrossRMWEdges(t *testing.T) {
	out := renderROS2GraphDOT(testROS2GraphMixedRMW())
	// same-RMW edges present
	if !strings.Contains(out, `"/talker [cyclonedds]" -> "/listener [cyclonedds]" [label="/chatter"];`) {
		t.Errorf("missing cyclonedds DOT edge:\n%s", out)
	}
	if !strings.Contains(out, `"/talker [fastrtps]" -> "/listener [fastrtps]" [label="/chatter"];`) {
		t.Errorf("missing fastrtps DOT edge:\n%s", out)
	}
	// cross-RMW edges must NOT appear
	if strings.Contains(out, `"/talker [cyclonedds]" -> "/listener [fastrtps]"`) ||
		strings.Contains(out, `"/talker [fastrtps]" -> "/listener [cyclonedds]"`) {
		t.Errorf("cross-RMW DOT edge drawn (WDY-1712):\n%s", out)
	}
}

func TestROS2DomainPtr(t *testing.T) {
	if got := ros2DomainPtr(-1); got != nil {
		t.Errorf("ros2DomainPtr(-1) = %v, want nil", got)
	}
	if got := ros2DomainPtr(0); got == nil || *got != 0 {
		t.Errorf("ros2DomainPtr(0) = %v, want 0 (domain 0 is valid)", got)
	}
	if got := ros2DomainPtr(42); got == nil || *got != 42 {
		t.Errorf("ros2DomainPtr(42) = %v", got)
	}
}

// TestROS2ExecDeviceFlagNotForwarded guards WDY-1707: --device (and --json)
// appearing after the ros2 command word must be stripped from the forwarded
// args and the extracted value returned so it can select the target device —
// not forwarded to the remote ros2 process which rejects unknown flags.
//
// Implementation note: cobra's SetInterspersed(false) stops all flag parsing
// at the first positional, so post-positional --device always lands in
// Flags().Args() regardless of whether --device is registered locally.
// The fix uses stripWendyExecGlobals to peel off --device/--json in RunE.
func TestROS2ExecDeviceFlagNotForwarded(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		wantDevice string
		wantJSON   bool
		wantFwd    []string
	}{
		{
			name:       "device after command (space form)",
			args:       []string{"node", "info", "/talker", "--device", "host"},
			wantDevice: "host",
			wantFwd:    []string{"node", "info", "/talker"},
		},
		{
			name:       "device after command (equals form)",
			args:       []string{"node", "info", "/talker", "--device=host"},
			wantDevice: "host",
			wantFwd:    []string{"node", "info", "/talker"},
		},
		{
			name:       "device before command (pre-positional, no strip needed)",
			args:       []string{"node", "info", "/talker"},
			wantDevice: "",
			wantFwd:    []string{"node", "info", "/talker"},
		},
		{
			name:     "json after command",
			args:     []string{"node", "list", "--json"},
			wantJSON: true,
			wantFwd:  []string{"node", "list"},
		},
		{
			name:       "device and ros2 flags coexist",
			args:       []string{"topic", "echo", "/chatter", "--once", "--device", "edge.local"},
			wantDevice: "edge.local",
			wantFwd:    []string{"topic", "echo", "/chatter", "--once"},
		},
		{
			name:       "trailing bare --device (no value) not dropped",
			args:       []string{"node", "list", "--device"},
			wantDevice: "",
			wantFwd:    []string{"node", "list", "--device"},
		},
		{
			name:       "double dash escapes remaining args verbatim",
			args:       []string{"run", "mypkg", "--", "--device", "/dev/ttyUSB0"},
			wantDevice: "",
			wantFwd:    []string{"run", "mypkg", "--", "--device", "/dev/ttyUSB0"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotDevice, gotJSON, gotFwd := stripWendyExecGlobals(tc.args)
			if gotDevice != tc.wantDevice {
				t.Errorf("device = %q, want %q", gotDevice, tc.wantDevice)
			}
			if gotJSON != tc.wantJSON {
				t.Errorf("json = %v, want %v", gotJSON, tc.wantJSON)
			}
			if !reflect.DeepEqual(gotFwd, tc.wantFwd) {
				t.Errorf("forwarded args = %v, want %v", gotFwd, tc.wantFwd)
			}
		})
	}
}

// TestROS2ExecForwardsFlags guards WDY-1553: the raw escape hatch must forward
// --flags meant for ros2 verbatim instead of rejecting them as unknown flags,
// while still parsing wendy's own flags when they precede the ros2 command.
func TestROS2ExecForwardsFlags(t *testing.T) {
	// --once belongs to ros2 and must survive as a positional, not error out.
	cmd := newROS2ExecCmd()
	args := []string{"topic", "echo", "/chatter", "--once"}
	if err := cmd.ParseFlags(args); err != nil {
		t.Fatalf("ParseFlags(%v) = %v, want nil (ros2 flags must forward verbatim)", args, err)
	}
	if got := cmd.Flags().Args(); !reflect.DeepEqual(got, args) {
		t.Errorf("forwarded args = %v, want %v", got, args)
	}

	// A leading --domain is wendy's own flag: parse it, forward the rest verbatim.
	cmd = newROS2ExecCmd()
	if err := cmd.ParseFlags([]string{"--domain", "5", "topic", "echo", "--once"}); err != nil {
		t.Fatalf("ParseFlags with leading --domain = %v, want nil", err)
	}
	if got, _ := cmd.Flags().GetInt32("domain"); got != 5 {
		t.Errorf("--domain = %d, want 5", got)
	}
	if got, want := cmd.Flags().Args(), []string{"topic", "echo", "--once"}; !reflect.DeepEqual(got, want) {
		t.Errorf("forwarded args = %v, want %v", got, want)
	}
}

// ── ros2RPCError regression tests (WDY-1708) ───────────────────────────────
//
// These tests lock the exit-code contract: hard CLI failures must propagate a
// non-nil error so the entrypoint can call os.Exit(1). The "app image does not
// include the ros2 CLI" FailedPrecondition is the canonical hard-failure path
// reported in WDY-1708.

// TestROS2RPCError_FailedPreconditionIsNonNil guards against any future change
// that silently swallows FailedPrecondition errors. A non-nil return is required
// so RunE → cobra → main.go → os.Exit(1) fires correctly (WDY-1708 regression).
func TestROS2RPCError_FailedPreconditionIsNonNil(t *testing.T) {
	// Simulate "app image does not include the ros2 CLI" coming from the agent.
	agentErr := status.Error(codes.FailedPrecondition,
		`ROS 2 app image "myapp:latest" runs rmw_fastrtps_cpp but does not include the ros2 CLI, `+
			`so 'wendy device ros2' cannot inspect it; install the CLI in the app image`)

	got := ros2RPCError(agentErr)
	if got == nil {
		t.Fatal("ros2RPCError(FailedPrecondition) = nil, want non-nil error (WDY-1708: must produce non-zero exit)")
	}
	// The message from the agent must be preserved so the user sees it.
	if !strings.Contains(got.Error(), "does not include the ros2 CLI") {
		t.Errorf("ros2RPCError message = %q; should preserve the agent's description", got.Error())
	}
}

func TestROS2RPCError_LegacyAgentRequiresUpdateForSystemGraph(t *testing.T) {
	err := ros2RPCError(status.Error(codes.FailedPrecondition,
		"no running ROS 2 containers found; deploy an app with a frameworks.ros2 config first"))
	if err == nil || !strings.Contains(err.Error(), "wendy device update") || !strings.Contains(err.Error(), "without deploying an app") {
		t.Fatalf("legacy agent should explain how to enable system inspection: %v", err)
	}
}

func TestROS2RPCError_ExplicitAppScopePreservesError(t *testing.T) {
	msg := "no running ROS 2 containers found; use explicit host inspection with a domain ID for robot/host sensors, or deploy an app with a frameworks.ros2 config for app-scoped inspection"
	err := ros2RPCError(status.Error(codes.FailedPrecondition, msg))
	if err == nil || err.Error() != msg {
		t.Fatalf("app-scoped error = %v, want %q", err, msg)
	}
}

// TestROS2RPCError_UnimplementedIsNonNil ensures an agent that is too old to
// support ROS 2 inspection still causes a non-zero exit.
func TestROS2RPCError_UnimplementedIsNonNil(t *testing.T) {
	agentErr := status.Error(codes.Unimplemented, "unknown service agentpb.v2.ROS2Service")

	got := ros2RPCError(agentErr)
	if got == nil {
		t.Fatal("ros2RPCError(Unimplemented) = nil, want non-nil error (WDY-1708: must produce non-zero exit)")
	}
}

// TestROS2RPCError_OtherGRPCCodeIsNonNil verifies that transport errors
// (Unavailable, Internal, etc.) are not swallowed.
func TestROS2RPCError_OtherGRPCCodeIsNonNil(t *testing.T) {
	for _, code := range []codes.Code{
		codes.Unavailable,
		codes.Internal,
		codes.DeadlineExceeded,
		codes.Unknown,
	} {
		err := ros2RPCError(status.Error(code, "some transport error"))
		if err == nil {
			t.Errorf("ros2RPCError(%v) = nil, want non-nil (WDY-1708)", code)
		}
	}
}

// TestROS2RPCError_PlainErrorPassesThrough verifies that a non-gRPC error is
// returned as-is (non-nil).
func TestROS2RPCError_PlainErrorPassesThrough(t *testing.T) {
	plain := errors.New("connection refused")
	if got := ros2RPCError(plain); got == nil {
		t.Fatal("ros2RPCError(plain error) = nil, want non-nil")
	}
	if got := ros2RPCError(plain); got != plain {
		t.Errorf("ros2RPCError(plain) = %v, want same error identity", got)
	}
}

// ── drainEchoStream tests (WDY-1708 claim b) ───────────────────────────────

// fakeEchoStream is an echoRecvStream that returns a fixed set of messages
// then io.EOF.
type fakeEchoStream struct {
	msgs []*agentpbv2.ROS2Message
	pos  int
}

func (f *fakeEchoStream) Recv() (*agentpbv2.ROS2Message, error) {
	if f.pos >= len(f.msgs) {
		return nil, io.EOF
	}
	m := f.msgs[f.pos]
	f.pos++
	return m, nil
}

// TestDrainEchoStream_ZeroMessages: stream immediately EOFs → exit 0 AND
// stderr notice containing the topic name (WDY-1708 claim b).
func TestDrainEchoStream_ZeroMessages(t *testing.T) {
	stream := &fakeEchoStream{} // no messages, Recv returns io.EOF immediately
	var stderr bytes.Buffer
	err := drainEchoStream(context.Background(), stream, "/does_not_exist", false, &stderr)
	if err != nil {
		t.Errorf("drainEchoStream zero-messages = %v, want nil (exit 0 is intentional per WDY-1708)", err)
	}
	notice := stderr.String()
	if !strings.Contains(notice, "/does_not_exist") {
		t.Errorf("stderr notice %q does not mention the topic name", notice)
	}
	if notice == "" {
		t.Error("stderr was empty — user would receive no feedback on a silent echo (WDY-1708)")
	}
}

// TestDrainEchoStream_MessagesReceived: stream delivers messages → exit 0,
// no stderr notice emitted.
func TestDrainEchoStream_MessagesReceived(t *testing.T) {
	stream := &fakeEchoStream{
		msgs: []*agentpbv2.ROS2Message{
			{Topic: "/chatter", Yaml: "data: hello\n"},
			{Topic: "/chatter", Yaml: "data: world\n"},
		},
	}
	var stderr bytes.Buffer
	err := drainEchoStream(context.Background(), stream, "/chatter", false, &stderr)
	if err != nil {
		t.Errorf("drainEchoStream with messages = %v, want nil", err)
	}
	if notice := stderr.String(); notice != "" {
		t.Errorf("unexpected stderr output %q — notice must not appear when messages were received", notice)
	}
}

// TestDrainEchoStream_CtxCancelZeroMessages: ctrl-c with zero messages received
// → exit 0 and notice is still emitted (acceptable; user stopped a silent topic).
func TestDrainEchoStream_CtxCancelZeroMessages(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancel, simulating ctrl-c
	// Stream returns a context error on Recv (simulates gRPC honouring ctx).
	stream := &errOnFirstEchoRecv{err: ctx.Err()}
	var stderr bytes.Buffer
	err := drainEchoStream(ctx, stream, "/idle_topic", false, &stderr)
	if err != nil {
		t.Errorf("drainEchoStream ctx-cancel = %v, want nil", err)
	}
	// Notice is acceptable (and expected) when ctrl-c fires after zero messages.
	if notice := stderr.String(); !strings.Contains(notice, "/idle_topic") {
		t.Errorf("stderr %q should mention the topic on ctrl-c with zero messages", notice)
	}
}

// errOnFirstEchoRecv is an echoRecvStream that always returns a fixed error.
type errOnFirstEchoRecv struct{ err error }

func (e *errOnFirstEchoRecv) Recv() (*agentpbv2.ROS2Message, error) {
	return nil, e.err
}

// TestROS2CommandTree locks the WDY-1722 command surface: the action,
// lifecycle, and component groups and their subcommands must be registered,
// so a missing AddCommand is caught without a live device.
func TestROS2CommandTree(t *testing.T) {
	root := newROS2Cmd()
	find := func(parent *cobra.Command, name string) *cobra.Command {
		t.Helper()
		for _, c := range parent.Commands() {
			if c.Name() == name {
				return c
			}
		}
		t.Fatalf("%q has no %q subcommand", parent.Name(), name)
		return nil
	}
	want := map[string][]string{
		"action":    {"list", "info", "send_goal", "cancel"},
		"lifecycle": {"nodes", "get", "list", "set"},
		"component": {"list", "load", "unload"},
	}
	for group, subs := range want {
		g := find(root, group)
		for _, sub := range subs {
			child := find(g, sub)
			if child.Flag("domain") == nil {
				t.Errorf("%s %s: missing --domain flag", group, sub)
			}
		}
	}
	// send_goal must expose --feedback.
	if find(find(root, "action"), "send_goal").Flag("feedback") == nil {
		t.Errorf("action send_goal: missing --feedback flag")
	}
}

type unsupportedActionStream struct{}

func (unsupportedActionStream) Recv() (*agentpbv2.ROS2ExecOutput, error) {
	return nil, status.Error(codes.Unimplemented, "unknown method SendActionGoal")
}

func TestROS2ActionReceiveUpgradeHint(t *testing.T) {
	err := drainROS2Exec(t.Context(), unsupportedActionStream{}, []string{"action", "send_goal", "/move"})
	if err == nil || !strings.Contains(err.Error(), "wendy device update") {
		t.Fatalf("expected agent update hint, got %v", err)
	}
}
