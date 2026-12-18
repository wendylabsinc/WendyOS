package commands

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

// Exercise gRPC's actual dial deadline: its default budget otherwise cuts off
// the combined Cloud admission, end-to-end TLS, and HTTP/2 startup sequence.
func TestCloudConnectBudgetPreservesRPCCancellation(t *testing.T) {
	operator, _, _, _, expected := cloudIntermediatePKI(t)
	deadline := make(chan time.Time, 1)
	stopped := make(chan struct{})
	conn, err := connectCloudAgentTransport(context.Background(), operator, expected,
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			until, ok := ctx.Deadline()
			if !ok {
				until = time.Time{}
			}
			deadline <- until
			<-ctx.Done()
			close(stopped)
			return nil, ctx.Err()
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.Conn.Connect()
	select {
	case until := <-deadline:
		if remaining := time.Until(until); remaining < 55*time.Second || remaining > 65*time.Second {
			t.Fatalf("Cloud connection budget = %v, want approximately one minute", remaining)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("gRPC did not start the Cloud dial")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
	if status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("short RPC deadline = %v, want DeadlineExceeded", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("closing the connection did not cancel its outstanding dial")
	}
}

// Inspect the HTTP/2 setting after gRPC has applied all dial options. The
// Cloud bulk window must not override the live viewer's backpressure.
func TestCloudCameraStreamWindow(t *testing.T) {
	if !isolatedCloudTLSProcess(t) {
		return
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WENDY_TLS_SESSION_STORE", "file")
	operator, serverTLS := fallbackTransportPKI(t)
	agentListener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer agentListener.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	broker := grpc.NewServer(grpc.Creds(credentials.NewTLS(serverTLS(99))))
	cloudpb.RegisterTunnelBrokerServiceServer(broker, &fallbackTransportBroker{targets: map[int32]string{42: agentListener.Addr().String()}})
	go broker.Serve(listener)
	defer broker.Stop()
	auth := &config.AuthConfig{CloudGRPC: listener.Addr().String(), Certificates: []config.CertificateInfo{operator}}
	deviceTLS := serverTLS(42)
	deviceTLS.NextProtos = []string{"h2"}
	asset := cloudAssetFixture(42, "camera")
	target := cloudDiscoveryDevice{cloudAssetMetadata: asset, legacy: asset, key: "42"}
	checked := errors.New("checked stream window")
	prev := resolveCameraTargetFn
	t.Cleanup(func() { resolveCameraTargetFn = prev })
	for _, tc := range []struct {
		args   []string
		window uint32
	}{
		{[]string{"view"}, 256 << 10},
		{[]string{"watch", "--stdout"}, 256 << 10},
		{[]string{"view", "--stdout", "--raw"}, 8 << 20},
		{[]string{"list"}, 8 << 20},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			resolveCameraTargetFn = func(ctx context.Context, _ ...resolveOption) (*SelectedDevice, error) {
				agent, err := connectCloudDiscoveryTransport(ctx, auth, target, auth.CloudGRPC)
				if err != nil {
					t.Fatal(err)
				}
				defer agent.Close()
				agent.Conn.Connect()
				deadline := time.Now().Add(4 * time.Second)
				if err := agentListener.SetDeadline(deadline); err != nil {
					t.Fatal(err)
				}
				server, err := agentListener.Accept()
				if err != nil {
					t.Fatal(err)
				}
				defer server.Close()
				if err := server.SetDeadline(deadline); err != nil {
					t.Fatal(err)
				}
				peer := tls.Server(server, deviceTLS)
				if _, err := io.CopyN(io.Discard, peer, int64(len(http2.ClientPreface))); err != nil {
					t.Fatal(err)
				}
				f, err := http2.NewFramer(nil, peer).ReadFrame()
				if err != nil {
					t.Fatal(err)
				}
				settings, ok := f.(*http2.SettingsFrame)
				if !ok {
					t.Fatalf("first HTTP/2 frame = %T, want SETTINGS", f)
				}
				got, ok := settings.Value(http2.SettingInitialWindowSize)
				if !ok || got != tc.window {
					t.Fatalf("stream window = %d, want %d", got, tc.window)
				}
				return nil, checked
			}
			cmd := newCameraCmd()
			cmd.SetArgs(tc.args)
			cmd.SetErr(io.Discard)
			cmd.SetOut(io.Discard)
			if err := cmd.ExecuteContext(t.Context()); err != checked {
				t.Fatalf("camera %s resolution: %v", tc.args, err)
			}
		})
	}
}
