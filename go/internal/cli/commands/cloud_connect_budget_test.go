package commands

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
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

// Report the actual HTTP/2 stream window on the RPC that carries the video.
// Replay the preface so the normal gRPC server still handles the connection.
type windowCredentials struct {
	credentials.TransportCredentials
}
type windowAuth struct {
	credentials.AuthInfo
	window uint32
}
type replayConn struct {
	net.Conn
	reader io.Reader
}

func (c replayConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func (c windowCredentials) ServerHandshake(raw net.Conn) (net.Conn, credentials.AuthInfo, error) {
	conn, auth, err := c.TransportCredentials.ServerHandshake(raw)
	if err != nil {
		return nil, nil, err
	}
	var buf bytes.Buffer
	r := io.TeeReader(conn, &buf)
	if _, err := io.CopyN(io.Discard, r, int64(len(http2.ClientPreface))); err != nil {
		return nil, nil, err
	}
	f, err := http2.NewFramer(nil, r).ReadFrame()
	if err != nil {
		return nil, nil, err
	}
	settings, ok := f.(*http2.SettingsFrame)
	if !ok {
		return nil, nil, fmt.Errorf("first frame = %T, want SETTINGS", f)
	}
	window, _ := settings.Value(http2.SettingInitialWindowSize)
	return replayConn{conn, io.MultiReader(&buf, conn)}, windowAuth{auth, window}, nil
}

type windowAgent struct {
	agentpb.UnimplementedWendyAgentServiceServer
	agentpb.UnimplementedWendyVideoServiceServer
	initial, viewer *agentpb.GetAgentVersionResponse
	window          atomic.Uint32
}

func (a *windowAgent) GetAgentVersion(ctx context.Context, _ *agentpb.GetAgentVersionRequest) (*agentpb.GetAgentVersionResponse, error) {
	version := a.initial
	p, _ := peer.FromContext(ctx)
	if p.AuthInfo.(windowAuth).window == 256<<10 {
		version = a.viewer
	}
	if version == nil {
		return nil, status.Error(codes.Unimplemented, "unknown agent")
	}
	return version, nil
}

func (a *windowAgent) ListVideoDevices(ctx context.Context, _ *agentpb.ListVideoDevicesRequest) (*agentpb.ListVideoDevicesResponse, error) {
	p, _ := peer.FromContext(ctx)
	a.window.Store(p.AuthInfo.(windowAuth).window)
	return &agentpb.ListVideoDevicesResponse{}, nil
}

func (a *windowAgent) StreamVideo(_ *agentpb.StreamVideoRequest, stream grpc.ServerStreamingServer[agentpb.VideoFrame]) error {
	p, _ := peer.FromContext(stream.Context())
	a.window.Store(p.AuthInfo.(windowAuth).window)
	return stream.Send(&agentpb.VideoFrame{Data: []byte{1}})
}

func TestCloudCameraStreamWindow(t *testing.T) {
	if !isolatedCloudTLSProcess(t) {
		return
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WENDY_TLS_SESSION_STORE", "file")
	operator, serverTLS := fallbackTransportPKI(t)
	prev := resolveCameraTargetFn
	t.Cleanup(func() { resolveCameraTargetFn = prev })
	modern := &agentpb.GetAgentVersionResponse{Featureset: []string{"video-h264-recovery"}}
	legacy := &agentpb.GetAgentVersionResponse{Featureset: []string{"camera"}}
	for _, tc := range []struct {
		name            string
		initial, viewer *agentpb.GetAgentVersionResponse
		args            []string
		window          uint32
		tunnels         int
	}{
		{"supported", modern, modern, []string{"view"}, 256 << 10, 2},
		{"slow management", modern, modern, []string{"view"}, 256 << 10, 2},
		{"slow viewer", modern, modern, []string{"view"}, 256 << 10, 2},
		{"alias", modern, modern, []string{"watch"}, 256 << 10, 2},
		{"old", legacy, nil, []string{"view"}, 8 << 20, 1},
		{"unknown", nil, nil, []string{"watch"}, 8 << 20, 1},
		{"rollback", modern, legacy, []string{"view"}, 8 << 20, 2},
		{"failed probe", modern, nil, []string{"view"}, 8 << 20, 2},
		{"no spare tunnel", modern, modern, []string{"view"}, 8 << 20, 1},
		{"raw", modern, nil, []string{"view", "--raw"}, 8 << 20, 1},
		{"list", modern, nil, []string{"list"}, 8 << 20, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serve := func(s *grpc.Server) string {
				ln, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				go s.Serve(ln)
				t.Cleanup(s.Stop)
				return ln.Addr().String()
			}
			agent := &windowAgent{initial: tc.initial, viewer: tc.viewer}
			s := grpc.NewServer(grpc.Creds(windowCredentials{credentials.NewTLS(serverTLS(42))}))
			agentpb.RegisterWendyAgentServiceServer(s, agent)
			agentpb.RegisterWendyVideoServiceServer(s, agent)
			tunnel := &fallbackTransportBroker{targets: map[int32]string{42: serve(s)}}
			var attempts atomic.Int32
			broker := grpc.NewServer(grpc.Creds(credentials.NewTLS(serverTLS(99))),
				grpc.StreamInterceptor(func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, handle grpc.StreamHandler) error {
					n := attempts.Add(1)
					if n == 2 && tc.name == "no spare tunnel" {
						return status.Error(codes.ResourceExhausted, "relay full")
					}
					// Either lazy connection can take longer to open than
					// the two-second version probe on an established channel.
					if (n == 1 && tc.name == "slow management") || (n == 2 && tc.name == "slow viewer") {
						select {
						case <-time.After(2500 * time.Millisecond):
						case <-stream.Context().Done():
							return stream.Context().Err()
						}
					}
					return handle(srv, stream)
				}))
			cloudpb.RegisterTunnelBrokerServiceServer(broker, tunnel)
			auth := &config.AuthConfig{CloudGRPC: serve(broker), Certificates: []config.CertificateInfo{operator}}
			asset := cloudAssetFixture(42, "camera")
			target := cloudDiscoveryDevice{cloudAssetMetadata: asset, legacy: asset, key: "42"}
			resolveCameraTargetFn = func(ctx context.Context, _ ...resolveOption) (*SelectedDevice, error) {
				c, err := connectCloudDiscoveryTransport(ctx, auth, target, auth.CloudGRPC)
				return &SelectedDevice{Agent: c}, err
			}
			cmd := newCameraCmd()
			args := tc.args
			if args[0] != "list" {
				args = append(args, "--id", "1", "--stdout", "--non-interactive")
			}
			cmd.SetArgs(args)
			cmd.SetErr(io.Discard)
			cmd.SetOut(io.Discard)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := cmd.ExecuteContext(ctx); err != nil {
				t.Fatal(err)
			}
			if got := agent.window.Load(); got != tc.window {
				t.Fatalf("stream window = %d, want %d", got, tc.window)
			}
			if tc.name == "no spare tunnel" && attempts.Load() != 2 {
				t.Fatalf("tunnel attempts = %d, want 2", attempts.Load())
			}
			tunnel.mu.Lock()
			defer tunnel.mu.Unlock()
			if len(tunnel.opened) != tc.tunnels {
				t.Fatalf("opened tunnels %v, want %d", tunnel.opened, tc.tunnels)
			}
		})
	}
}
