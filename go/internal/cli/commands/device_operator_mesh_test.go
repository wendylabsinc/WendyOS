package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/sessionbroker"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

func TestMeshSelectorBothPathsMCPAndOrdinaryDeviceInfo(t *testing.T) {
	for _, device := range []string{"22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"} {
		t.Run(device, func(t *testing.T) {
			meshSelectorOrdinaryDeviceInfo(t, "mesh://11111111-1111-4111-8111-111111111111/"+device)
		})
	}
}
func meshSelectorOrdinaryDeviceInfo(t *testing.T, selector string) {
	setTempConfig(t, &config.Config{})
	t.Setenv("WENDY_AGENT_SOCKET", "")
	oldFlag, oldJSON, oldConnect, oldDescribe := deviceFlag, jsonOutput, connectOperatorMeshSelector, describeOperatorMeshTarget
	t.Cleanup(func() {
		deviceFlag, jsonOutput, connectOperatorMeshSelector, describeOperatorMeshTarget = oldFlag, oldJSON, oldConnect, oldDescribe
	})
	deviceFlag, jsonOutput = selector, true
	describeOperatorMeshTarget = func(context.Context, string) (sessionbroker.OperatorTargetInfo, error) {
		return sessionbroker.OperatorTargetInfo{Platform: "WendyOS"}, nil
	}
	calls := 0
	connectOperatorMeshSelector = func(_ context.Context, device string) (*grpcclient.AgentConnection, error) {
		calls++
		if device != selector {
			t.Fatal("mesh selector identity changed", device)
		}
		transport, err := grpc.NewClient("passthrough:///mesh-selector-command-fixture", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithUnaryInterceptor(func(context.Context, string, any, any, *grpc.ClientConn, grpc.UnaryInvoker, ...grpc.CallOption) error {
			return status.Error(codes.Unimplemented, "optional fixture method")
		}))
		if err != nil {
			t.Fatal(err)
		}
		client := grpcclient.NewFromConn(transport)
		client.Host = selector
		client.Addr = selector
		client.IsSessionProxy = true
		client.IsMTLS = true
		client.AgentService = &deviceInfoClient{updateStatus: func(context.Context, *agentpb.GetOSUpdateStatusRequest) (*agentpb.GetOSUpdateStatusResponse, error) {
			return &agentpb.GetOSUpdateStatusResponse{}, nil
		}}
		client.CacheAgentVersion(&agentpb.GetAgentVersionResponse{Version: "retained-mesh-agent", Hostname: "adjacent-router"})
		return client, nil
	}
	ctx := context.Background()
	client, err := connectToAgent(ctx, NonInteractive())
	if err != nil {
		t.Fatal(err)
	}
	client.Close()
	target, err := resolveTargetInner(ctx, NonInteractive())
	if err != nil {
		t.Fatal(err)
	}
	if target.Selector != selector {
		t.Fatal("selection replaced full mesh identity", target.Selector)
	}
	target.Close()
	client, err = connectMCPDevice(ctx, mcpStartupAddress(selector))
	if err != nil {
		t.Fatal(err)
	}
	client.Close()
	cmd := newDeviceInfoCmd()
	cmd.SetContext(ctx)
	output, err := captureCommandStdout(t, func() error { return cmd.RunE(cmd, nil) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "retained-mesh-agent") {
		t.Fatal("ordinary device info did not consume selected retained agent", output)
	}
	if calls != 4 {
		t.Fatalf("expected four normal selection paths, got%d", calls)
	}
	root := newDeviceLocalMeshCmd()
	if command, _, err := root.Find([]string{"connect"}); err != nil || command.Name() != "connect" {
		t.Fatal("connect entrypoint missing", err)
	}
}

func TestMeshLiteSelectorChoosesNativeProvider(t *testing.T) {
	const selector = "mesh://11111111-1111-4111-8111-111111111111/33333333-3333-4333-8333-333333333333"
	setTempConfig(t, &config.Config{})
	oldFlag, oldFromEnv, oldDescribe, oldConnect := deviceFlag, deviceFlagFromEnv, describeOperatorMeshTarget, connectOperatorMeshSelector
	t.Cleanup(func() {
		deviceFlag, deviceFlagFromEnv, describeOperatorMeshTarget, connectOperatorMeshSelector = oldFlag, oldFromEnv, oldDescribe, oldConnect
	})
	deviceFlag = ""
	describeOperatorMeshTarget = func(context.Context, string) (sessionbroker.OperatorTargetInfo, error) {
		return sessionbroker.OperatorTargetInfo{Selector: selector, Tenant: "11111111-1111-4111-8111-111111111111", Device: "33333333-3333-4333-8333-333333333333", Principal: "spiffe://wendy.sh/tenant/11111111-1111-4111-8111-111111111111/device/33333333-3333-4333-8333-333333333333", Name: "C5", Platform: "Lite", Transport: "mtls-v1", Caps: []string{"sensors", "future-optional"}}, nil
	}
	connectOperatorMeshSelector = func(context.Context, string) (*grpcclient.AgentConnection, error) {
		t.Fatal("Lite target must not receive a gRPC agent probe")
		return nil, nil
	}
	// --device, then WENDY_DEVICE, which the root pre-run copies into deviceFlag.
	for _, fromEnv := range []bool{false, true} {
		deviceFlag = selector
		if fromEnv {
			deviceFlag = ""
			t.Setenv(deviceEnvVar, selector)
			applyDeviceEnv()
		}
		picked, err := resolveTargetInner(context.Background(), NonInteractive())
		if err != nil {
			t.Fatal(err)
		}
		if picked.Agent != nil || picked.External == nil || picked.Provider == nil || picked.Provider.Key() != "wendy-lite" || picked.External.ConnectionType() != "Mesh" || picked.External.ConnectionInfo["caps"] != "sensors,future-optional" {
			t.Fatalf("Lite selection %#v", picked)
		}
		if picked.Selector != selector {
			t.Fatal("selection replaced full mesh identity", picked.Selector)
		}
		picked.Close()
	}
	// Existing agent-only commands keep their clear protocol/capability error.
	_, err := connectToAgent(context.Background(), NonInteractive())
	if err == nil || !strings.Contains(err.Error(), "WendyOS") {
		t.Fatal("agent-only command", err)
	}
}

func TestOperatorMeshConnectRejectsManualTargeting(t *testing.T) {
	for _, flag := range []string{"address", "router", "transport", "psm"} {
		t.Run(flag, func(t *testing.T) {
			cmd := newDeviceOperatorMeshConnectCmd()
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{"--" + flag + "=unused"})
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "unknown flag") {
				t.Fatalf("manual targeting must be rejected before loading credentials: %v", err)
			}
		})
	}
}

func TestNetConnectFailureMessage(t *testing.T) {
	for _, tc := range []struct {
		reason error
		want   string
	}{
		{sessionbroker.ErrCarrierStartupTimeout, "Failed to start Wendy Net within 10 seconds."},
		{context.Canceled, "Connecting to Wendy Net was canceled."},
		{sessionbroker.ErrNoReadyCarrier, sessionbroker.ErrNoReadyCarrier.Error()},
	} {
		if got := netConnectFailureMessage(tc.reason, 10*time.Second); got != tc.want {
			t.Errorf("message for %v = %q, want %q", tc.reason, got, tc.want)
		}
	}
}

func TestNetConnectCarrierOutput(t *testing.T) {
	saved := jsonOutput
	defer func() { jsonOutput = saved }()
	jsonOutput = false
	client := &grpcclient.AgentConnection{OperatorCarrierStatus: grpcclient.OperatorCarrierStatus{OperatorCarriers: []string{"tcp"}}}
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	render := func() string {
		out.Reset()
		if err := printOperatorConnect(cmd, client); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := render(); got != "Wendy Net is enabled with TCP.\n" {
		t.Fatal(got)
	}
	client.UnavailableCarriers = []string{"usb"}
	if got := render(); !strings.Contains(got, "Unavailable carriers: USB.") || strings.Contains(got, "--local-cli") {
		t.Fatal(got)
	}
	client.CarrierReasons = map[string]string{"usb": "usb_network_unavailable", "ble": "bluetooth_permission_denied"}
	client.UnavailableCarriers = []string{"ble", "usb"}
	got := render()
	if !strings.Contains(got, "BLE  Bluetooth access denied.") || !strings.Contains(got, "USB  No active USB network device detected.") || strings.Contains(got, "--local-cli") {
		t.Fatal(got)
	}
	t.Log(got)
	jsonOutput = true
	if got = render(); !json.Valid([]byte(got)) || !strings.Contains(got, `"ble":"bluetooth_permission_denied"`) {
		t.Fatal(got)
	}
	jsonOutput = false
	delete(client.CarrierReasons, "ble")
	client.UnavailableCarriers = []string{"usb"}
	client.PendingCarriers = []string{"ble"}
	got = render()
	t.Log(got)
	if !strings.Contains(got, "Carriers still starting in the background: BLE.") || !strings.HasSuffix(got, "Monitor startup with 'wendy net status --local-cli'.\n") {
		t.Fatal(got)
	}
	jsonOutput = true
	var reply struct {
		Selector, Transport string
		grpcclient.OperatorCarrierStatus
	}
	if got = render(); json.Unmarshal([]byte(got), &reply) != nil || reply.Transport != "operator-attachment" || strings.Join(reply.OperatorCarriers, ",") != "tcp" || strings.Join(reply.PendingCarriers, ",") != "ble" || strings.Join(reply.UnavailableCarriers, ",") != "usb" {
		t.Fatal(got)
	}
}

func TestNetStatusLocalCLI(t *testing.T) {
	saved, read := jsonOutput, readLocalOperatorStatus
	defer func() { jsonOutput, readLocalOperatorStatus = saved, read }()
	calls := 0
	readLocalOperatorStatus = func(ctx context.Context) (grpcclient.OperatorCarrierStatus, error) {
		calls++
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 3*time.Second {
			t.Fatal("unbounded read")
		}
		return grpcclient.OperatorCarrierStatus{OperatorCarriers: []string{"tcp"}, PendingCarriers: []string{"lite-usb"}, UnavailableCarriers: []string{"ble", "usb"}, CarrierReasons: map[string]string{"ble": "bluetooth_powered_off", "usb": "usb_network_unavailable"}, AuthenticatedPeers: 2}, nil
	}
	run := func(args ...string) (string, error) {
		cmd := newNetCmd()
		cmd.PersistentFlags().String("device", "", "")
		cmd.SetArgs(append([]string{"status", "--local-cli"}, args...))
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		err := cmd.Execute()
		return out.String(), err
	}
	jsonOutput = false
	got, err := run()
	t.Log(got)
	if err != nil || strings.Join(strings.Fields(got), " ") != "Wendy Net is enabled. Carrier State Details TCP Ready LITE-USB Starting BLE Unavailable Bluetooth is turned off. USB Unavailable No active USB network device detected. Authenticated peers: 2" {
		t.Fatalf("%q %v", got, err)
	}
	jsonOutput = true
	got, err = run()
	if err != nil || !json.Valid([]byte(got)) || !strings.Contains(got, `"authenticatedPeers":2`) || !strings.Contains(got, `"ble":"bluetooth_powered_off"`) {
		t.Fatalf("%q %v", got, err)
	}
	if _, err = run("--device", "other"); err == nil || !strings.Contains(err.Error(), "not both") || calls != 2 {
		t.Fatalf("ambiguous target: %v calls=%d", err, calls)
	}
}
