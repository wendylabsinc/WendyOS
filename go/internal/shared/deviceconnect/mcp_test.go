package deviceconnect

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicepin"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type setupServer struct {
	agentpb.UnimplementedWendyAgentServiceServer
	pb.UnimplementedWendyProvisioningServiceServer
	pb.UnimplementedWendyAccessServiceServer
	shape pb.AccessShape
}

func (*setupServer) GetAgentVersion(context.Context, *agentpb.GetAgentVersionRequest) (*agentpb.GetAgentVersionResponse, error) {
	return &agentpb.GetAgentVersionResponse{Version: "fixture"}, nil
}
func (*setupServer) IsProvisioned(context.Context, *pb.IsProvisionedRequest) (*pb.IsProvisionedResponse, error) {
	return &pb.IsProvisionedResponse{ResponseType: &pb.IsProvisionedResponse_NotProvisioned{NotProvisioned: &pb.NotProvisionedResponse{}}}, nil
}
func (s *setupServer) GetAccess(context.Context, *pb.GetAccessRequest) (*pb.GetAccessResponse, error) {
	return &pb.GetAccessResponse{Shape: s.shape, KeylessApps: true}, nil
}
func serveSetupAgent(t *testing.T, shape pb.AccessShape) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	stub := &setupServer{shape: shape}
	agentpb.RegisterWendyAgentServiceServer(s, stub)
	pb.RegisterWendyProvisioningServiceServer(s, stub)
	pb.RegisterWendyAccessServiceServer(s, stub)
	go s.Serve(l)
	t.Cleanup(s.Stop)
	return l.Addr().String()
}

func TestMCPWiFiSetupChecksOpenAccessAndPins(t *testing.T) {
	t.Setenv("WENDY_AGENT_SOCKET", "")
	for _, tc := range []struct {
		name      string
		shape     pb.AccessShape
		wantSetup bool
		wantProbe bool
	}{
		{"first boot", pb.AccessShape_ACCESS_SHAPE_OPEN, true, true},
		{"closed with keyless apps", pb.AccessShape_ACCESS_SHAPE_CLOSED, false, true},
		{"unknown access", 0, false, true},
		{"saved local key", pb.AccessShape_ACCESS_SHAPE_OPEN, false, false},
		{"new pin during probe", pb.AccessShape_ACCESS_SHAPE_OPEN, false, true},
		{"no credentials", pb.AccessShape_ACCESS_SHAPE_OPEN, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr := serveSetupAgent(t, tc.shape)
			driver := agentdial.New()
			dir := t.TempDir()
			driver.OpenLocalPinStore = func() (*devicepin.Store, error) { return devicepin.OpenForLocalKeys(dir) }
			driver.LoopbackVM = func(int) (string, bool) { return "", false }
			if tc.name == "saved local key" {
				store, err := driver.OpenLocalPinStore()
				if err != nil {
					t.Fatal(err)
				}
				if err := store.CheckLocal([]string{"127.0.0.1"}, &x509.Certificate{RawSubjectPublicKeyInfo: []byte("fixture")}); err != nil {
					t.Fatal(err)
				}
			}
			probed := false
			driver.ConnectPlaintext = func(ctx context.Context, addr string) (*grpcclient.AgentConnection, error) {
				probed = true
				return grpcclient.Connect(ctx, addr)
			}
			driver.LoadPinConfig = func() (*config.Config, error) {
				cfg := &config.Config{}
				if tc.name != "no credentials" {
					cfg.Auth = []config.AuthConfig{{Certificates: []config.CertificateInfo{{OrganizationID: 1}}}}
				}
				if tc.name == "new pin during probe" && probed {
					cfg.SetDevicePin("127.0.0.1", 1, "cloud.example", "123", "")
				}
				return cfg, nil
			}
			direct := errors.New("ordinary authenticated resolution")
			transport := Transport{SetupDialer: driver, DialNamed: func(context.Context, string) (*grpcclient.AgentConnection, *models.ExternalDevice, bool, error) {
				return nil, nil, false, nil
			}, DialDirect: func(context.Context, string) (*grpcclient.AgentConnection, error) { return nil, direct }}
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			if _, err := transport.MCPDevice(ctx, addr); !errors.Is(err, direct) || probed {
				t.Fatalf("management used a setup probe: %v", err)
			}
			conn, unverified, err := transport.MCPWiFiDevice(ctx, addr)
			if conn != nil {
				defer conn.Close()
			}
			if probed != tc.wantProbe || unverified != tc.wantSetup {
				t.Fatalf("probe=%v unverified=%v err=%v", probed, unverified, err)
			}
			if tc.wantSetup {
				if err != nil || !conn.UnverifiedPlaintext() || conn.DevicePinKey != "127.0.0.1" {
					t.Fatalf("incorrect first-boot result: %v", err)
				}
			} else if conn != nil || !errors.Is(err, direct) {
				t.Fatalf("expected ordinary resolution: %v", err)
			}
		})
	}
}

func TestMCPWiFiBlocksUnavailableProfileAndNumericTargets(t *testing.T) {
	t.Setenv("WENDY_AGENT_SOCKET", "")
	unavailable := errors.New("pin store unavailable")
	driver := agentdial.New()
	driver.LoadPinConfig = func() (*config.Config, error) { return nil, unavailable }
	transport := Transport{SetupDialer: driver, DialNamed: func(context.Context, string) (*grpcclient.AgentConnection, *models.ExternalDevice, bool, error) {
		return nil, nil, false, nil
	}}
	for name, want := range map[string]error{"283": ErrNumericDevice, "283:50051": ErrNumericDevice, "host.local": unavailable} {
		if _, unverified, err := transport.MCPWiFiDevice(t.Context(), name); unverified || !errors.Is(err, want) {
			t.Errorf("%s returned unverified=%v err=%v", name, unverified, err)
		}
	}
}

func TestTransientConnectErrorRequiresSilence(t *testing.T) {
	for _, tc := range []struct {
		err   error
		retry bool
	}{
		{context.DeadlineExceeded, true},
		{errors.New("connection refused"), true},
		{&agentdial.NoAuthenticatedEndpointError{}, true},
		{failure.Wrap(status.Error(codes.Unavailable, "offline"), failure.NetworkUnavailable, failure.Retry), true},
		{&agentdial.NoAuthenticatedEndpointError{CertSeen: true}, false},
		{&agentdial.NoAuthenticatedEndpointError{Diagnostic: &agentdial.PinDiagnostic{}}, false},
		{agentdial.MissingLoginError{Refusal: &agentdial.NoAuthenticatedEndpointError{}}, false},
		{errors.Join(agentdial.ErrDeviceIdentityRefused, context.DeadlineExceeded), false},
		{status.Error(codes.PermissionDenied, "connection refused"), false},
		{errors.Join(config.ErrNotLoggedIn, context.DeadlineExceeded), false},
		{errors.Join(context.Canceled, context.DeadlineExceeded), false},
	} {
		if got := TransientConnectError(tc.err); got != tc.retry {
			t.Errorf("%T retry=%v, want %v", tc.err, got, tc.retry)
		}
	}
}

func TestMCPRequiresSelectorExceptForAdminSocket(t *testing.T) {
	driver := agentdial.New()
	driver.LoadPinConfig = func() (*config.Config, error) { t.Fatal("unexpected setup probe"); return nil, nil }
	transport := Transport{
		SetupDialer: driver,
		DialNamed: func(context.Context, string) (*grpcclient.AgentConnection, *models.ExternalDevice, bool, error) {
			t.Fatal("unexpected named lookup")
			return nil, nil, false, nil
		},
		DialDirect: func(context.Context, string) (*grpcclient.AgentConnection, error) {
			t.Fatal("unexpected direct dial")
			return nil, nil
		},
	}
	for _, socket := range []string{"", t.TempDir() + "/agent.sock"} {
		t.Setenv("WENDY_AGENT_SOCKET", socket)
		for _, target := range []string{"", " \t\n"} {
			for _, wifi := range []bool{false, true} {
				var conn *grpcclient.AgentConnection
				var err error
				var setup bool
				if wifi {
					conn, setup, err = transport.MCPWiFiDevice(t.Context(), target)
				} else {
					conn, err = transport.MCPDevice(t.Context(), target)
				}
				if setup {
					t.Fatal("blank target enabled first-boot setup")
				}
				if socket == "" {
					if conn != nil || err == nil {
						t.Fatalf("wifi=%v target=%q: expected rejection, got %v, %v", wifi, target, conn, err)
					}
				} else {
					if err != nil || conn == nil || conn.Host != "unix:"+socket {
						t.Fatalf("wifi=%v target=%q: expected socket, got %v, %v", wifi, target, conn, err)
					}
					conn.Close()
				}
			}
		}
	}
}
