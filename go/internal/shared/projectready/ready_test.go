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

func TestWaitUsesSimulatorForwards(t *testing.T) {
	listen := func() *net.TCPAddr {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		return l.Addr().(*net.TCPAddr)
	}
	decoy, forward, web := listen(), listen(), listen()
	conn := &grpcclient.AgentConnection{Host: "127.0.0.1", SimulatorName: "sim", ContainerService: &containerClient{current: runningSnapshot(0)}}
	cfg := &appconfig.AppConfig{
		AppID:        "app",
		Readiness:    &appconfig.ReadinessConfig{TCPSocket: &appconfig.TCPSocketProbe{Port: decoy.Port}},
		Entitlements: []appconfig.Entitlement{{Type: appconfig.EntitlementHTTP, Port: 8080}},
	}
	for _, kind := range []string{"mapped", "missing probe", "lookup error", "missing URL", "stale VM"} {
		t.Run(kind, func(t *testing.T) {
			r := HostRoutes()
			r.VMName = func(*grpcclient.AgentConnection) (string, error) {
				if kind == "stale VM" {
					return "", errors.New("stale simulator")
				}
				return "sim", nil
			}
			r.VMPort = func(_ context.Context, name string, port int) (int, error) {
				if name != "sim" || kind == "stale VM" {
					t.Fatal("unexpected mapping lookup")
				}
				switch port {
				case decoy.Port:
					if kind == "missing probe" {
						return 0, nil
					}
					if kind == "lookup error" {
						return 0, errors.New("unavailable")
					}
					return forward.Port, nil
				case 8080:
					if kind == "missing URL" {
						return 0, nil
					}
					return web.Port, nil
				}
				t.Fatalf("unexpected guest port %d", port)
				return 0, nil
			}
			var dialed string
			r.Dial = func(ctx context.Context, addr string) (net.Conn, error) {
				dialed = addr
				return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			}
			opts := WaitOptions{Timeout: 20 * time.Millisecond, PollInterval: time.Millisecond}
			wantURL, wantDial, status, readiness := "", "", StatusRunning, NotChecked
			if kind == "mapped" || kind == "missing URL" {
				opts.Timeout = time.Second
				wantDial, status, readiness = forward.String(), StatusReady, Passed
				if kind == "mapped" {
					wantURL = "http://" + web.String()
				}
			}
			got := r.Wait(t.Context(), conn, cfg, opts)
			if got.Err != nil || got.Status != status || got.Readiness != readiness || got.URL != wantURL || dialed != wantDial {
				t.Fatalf("outcome=%+v dialed=%q want=%q url=%q", got, dialed, wantDial, wantURL)
			}
		})
	}
}

func TestAfterStartStaleSimulatorDoesNotProbeLocalListener(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	// The named VM no longer has an agent endpoint. No VM inventory or
	// device access is needed to reject it.
	conn := &grpcclient.AgentConnection{
		Host: "127.0.0.1", SimulatorName: "stale",
		ContainerService: &containerClient{current: runningSnapshot(0)},
	}
	cfg := &appconfig.AppConfig{AppID: "app", Entitlements: []appconfig.Entitlement{{Type: appconfig.EntitlementHTTP, Port: listener.Addr().(*net.TCPAddr).Port}}}
	req := deploy.Request{Start: true, WaitReady: true, ReadinessTimeout: 1200 * time.Millisecond}
	got, err := AfterStart(t.Context(), conn, req, "app", nil, cfg)
	if err != nil || got.Status != StatusRunning || got.Readiness != NotChecked || got.URL != "" {
		t.Fatalf("stale simulator receipt=%+v error=%v", got, err)
	}
}
