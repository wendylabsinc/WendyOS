package projectready

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

type containerClient struct {
	agentpb.WendyContainerServiceClient
	current *agentpb.AppContainer
}

type containerList struct {
	grpc.ServerStreamingClient[agentpb.ListContainersResponse]
	current *agentpb.AppContainer
}

func (c *containerClient) ListContainers(context.Context, *agentpb.ListContainersRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[agentpb.ListContainersResponse], error) {
	return &containerList{current: c.current}, nil
}

func (s *containerList) Recv() (*agentpb.ListContainersResponse, error) {
	if s.current == nil {
		return nil, io.EOF
	}
	out := &agentpb.ListContainersResponse{Container: s.current}
	s.current = nil
	return out, nil
}

func TestAfterStartSeparatesStartFromReadiness(t *testing.T) {
	t.Setenv("PROJECTREADY_SYNTHETIC_VALUE", "must-not-appear")
	cfg := &appconfig.AppConfig{
		AppID:        "app",
		Hooks:        &appconfig.HooksConfig{PostStart: &appconfig.HookCommand{OpenURL: "https://${WENDY_HOSTNAME}/${WENDY_APP_ID}?value=${PROJECTREADY_SYNTHETIC_VALUE}"}},
		Entitlements: []appconfig.Entitlement{{Type: appconfig.EntitlementHTTP, Port: 8080}},
	}
	conn := &grpcclient.AgentConnection{Host: "192.0.2.1"}
	got, err := AfterStart(context.Background(), conn, deploy.Request{Start: true}, "app", nil, cfg, cfg)
	if err != nil || got.Status != "started" || got.Readiness != NotChecked || got.URL != "https://192.0.2.1/app?value=" {
		t.Fatalf("receipt=%+v error=%v", got, err)
	}
	var endpoints []Endpoint
	if err := json.Unmarshal(got.Endpoints, &endpoints); err != nil || len(endpoints) != 2 || endpoints[0].URL != got.URL || endpoints[1].URL != "http://192.0.2.1:8080" {
		t.Fatalf("endpoints=%+v error=%v", endpoints, err)
	}
}

func TestAfterStartUsesObservedRestartCountAndKeepsFailureReceipt(t *testing.T) {
	client := &containerClient{current: runningSnapshot(2)}
	conn := &grpcclient.AgentConnection{Host: "unix:/test/socket", ContainerService: client}
	req := deploy.Request{Start: true, WaitReady: true, ReadinessTimeout: 10 * time.Millisecond}
	cfg := &appconfig.AppConfig{AppID: "app", Entitlements: []appconfig.Entitlement{{Type: appconfig.EntitlementHTTP, Port: 8080}}}
	run := func(observed *agentpb.AppContainer) (deploy.Receipt, error) {
		return AfterStart(context.Background(), conn, req, "app", observed, cfg)
	}
	got, err := run(runningSnapshot(2))
	if err != nil || got.Status != StatusRunning || got.Readiness != NotChecked || got.URL != "" {
		t.Fatalf("existing run receipt=%+v error=%v", got, err)
	}
	got, err = run(nil)
	if !errors.Is(err, ErrAppCrashed) || got.Status != StatusCrashed || !strings.Contains(got.Message, "restarted 2") {
		t.Fatalf("restarted run receipt=%+v error=%v", got, err)
	}
	client.current = appSnapshot("app", agentpb.AppRunningState_STOPPED, 0, "exited", 0)
	got, err = run(nil)
	if !errors.Is(err, ErrAppCrashed) || got.Status != StatusCrashed || got.ExitCode == nil || *got.ExitCode != 0 || got.TerminationReason != "exited" {
		t.Fatalf("exited run receipt=%+v error=%v", got, err)
	}
}

func TestAfterStartCancellationAndInvalidInputs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := AfterStart(ctx, nil, deploy.Request{}, "app", nil)
	if !errors.Is(err, context.Canceled) || got.Status != "" {
		t.Fatalf("interruption receipt=%+v error=%v", got, err)
	}
	cfg := &appconfig.AppConfig{AppID: "app"}
	for _, configs := range [][]*appconfig.AppConfig{nil, {nil}, {cfg, cfg}, {{AppID: "other"}}} {
		got, err := AfterStart(context.Background(), &grpcclient.AgentConnection{}, deploy.Request{Start: true, WaitReady: true}, "app", nil, configs...)
		if err == nil || got.Status != "" {
			t.Fatalf("invalid configuration receipt=%+v error=%v", got, err)
		}
	}
}

func TestAfterStartConfirmsLoopbackProbe(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn := &grpcclient.AgentConnection{
		Host:             "127.0.0.1",
		ContainerService: &containerClient{current: runningSnapshot(0)},
	}
	conn.CacheAgentVersion(&agentpb.GetAgentVersionResponse{NetworkInterfaces: []*agentpb.NetworkInterface{{IpAddresses: []string{conn.Host}}}})
	cfg := &appconfig.AppConfig{AppID: "app", Entitlements: []appconfig.Entitlement{{Type: appconfig.EntitlementHTTP, Port: listener.Addr().(*net.TCPAddr).Port}}}
	req := deploy.Request{Start: true, WaitReady: true, ReadinessTimeout: 5 * time.Second}
	got, err := AfterStart(context.Background(), conn, req, "app", nil, cfg)
	if err != nil || got.Status != StatusReady || got.Readiness != Passed || got.URL != "http://"+listener.Addr().String() {
		t.Fatalf("ready receipt=%+v error=%v", got, err)
	}
}
