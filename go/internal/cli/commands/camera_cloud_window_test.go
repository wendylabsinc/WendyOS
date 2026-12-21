package commands

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/streamreason"
	"github.com/wendylabsinc/wendy/go/internal/shared/terminaloutput"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// adaptiveWindow is what the fixture agent records for a viewer that pinned
// no stream window: gRPC then starts small and sizes it from the link.
const adaptiveWindow = 0

// Report the HTTP/2 stream window the viewer asked for on the connection
// that carries each RPC. Replay the preface so the normal gRPC server still
// handles the connection.
type windowCredentials struct {
	credentials.TransportCredentials
}
type windowAuth struct {
	credentials.AuthInfo
	window uint32
	conn   net.Conn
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
	return replayConn{conn, io.MultiReader(&buf, conn)}, windowAuth{auth, window, raw}, nil
}

type windowAgent struct {
	agentpb.UnimplementedWendyAgentServiceServer
	agentpb.UnimplementedWendyVideoServiceServer
	version *agentpb.GetAgentVersionResponse
	// restartOnce ends the first stream as a producer restart, then drops
	// the connection that carried it.
	restartOnce atomic.Bool
	// needLogin refuses streams until SetCameraCredentials stores a login.
	needLogin atomic.Bool
	mu        sync.Mutex
	windows   []uint32
	last      net.Conn
}

func (a *windowAgent) record(ctx context.Context) windowAuth {
	p, _ := peer.FromContext(ctx)
	auth := p.AuthInfo.(windowAuth)
	a.mu.Lock()
	a.windows = append(a.windows, auth.window)
	a.last = auth.conn
	a.mu.Unlock()
	return auth
}

func (a *windowAgent) GetAgentVersion(context.Context, *agentpb.GetAgentVersionRequest) (*agentpb.GetAgentVersionResponse, error) {
	if a.version == nil {
		return nil, status.Error(codes.Unimplemented, "unknown agent")
	}
	return a.version, nil
}

func (a *windowAgent) ListVideoDevices(ctx context.Context, _ *agentpb.ListVideoDevicesRequest) (*agentpb.ListVideoDevicesResponse, error) {
	a.record(ctx)
	return &agentpb.ListVideoDevicesResponse{}, nil
}

func (a *windowAgent) StreamVideo(_ *agentpb.StreamVideoRequest, stream grpc.ServerStreamingServer[agentpb.VideoFrame]) error {
	auth := a.record(stream.Context())
	if a.restartOnce.Swap(false) {
		time.AfterFunc(100*time.Millisecond, func() { auth.conn.Close() })
		return streamreason.New(codes.Unavailable, "restarted", streamreason.CameraProducerRestarted, nil)
	}
	if a.needLogin.Load() {
		return streamreason.New(codes.FailedPrecondition, "no credentials", streamreason.IPCameraNoCredentials, map[string]string{"device_id": "1"})
	}
	return stream.Send(&agentpb.VideoFrame{Data: []byte{1}})
}

func (a *windowAgent) SetCameraCredentials(context.Context, *agentpb.SetCameraCredentialsRequest) (*agentpb.SetCameraCredentialsResponse, error) {
	a.needLogin.Store(false)
	return &agentpb.SetCameraCredentialsResponse{}, nil
}

// writerFunc runs when the command prints a status line.
type writerFunc func(string)

func (f writerFunc) Write(p []byte) (int, error) {
	f(string(p))
	return len(p), nil
}

// An encoded Cloud viewer keeps video current on one connection when the
// agent can recover from skipped video, and keeps the bulk window otherwise.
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
		name    string
		version *agentpb.GetAgentVersionResponse
		args    []string
		windows []uint32
		tunnels int
	}{
		{"supported", modern, []string{"view"}, []uint32{adaptiveWindow}, 1},
		{"slow tunnel", modern, []string{"view"}, []uint32{adaptiveWindow}, 1},
		{"alias", modern, []string{"watch"}, []uint32{adaptiveWindow}, 1},
		{"old agent", legacy, []string{"view"}, []uint32{8 << 20}, 2},
		{"unknown agent", nil, []string{"watch"}, []uint32{8 << 20}, 2},
		{"first tunnel refused", modern, []string{"view"}, []uint32{8 << 20}, 1},
		{"raw", modern, []string{"view", "--raw"}, []uint32{8 << 20}, 1},
		{"list", modern, []string{"list"}, []uint32{8 << 20}, 1},
		// The verified connection ends between two streams. Whatever answers
		// next was never checked, so the second stream must not let it skip.
		{"connection lost before rejoin", modern, []string{"view"}, []uint32{adaptiveWindow, 8 << 20}, 2},
		// The verified connection ends while the user types the camera
		// password. The login and the stream after it need a new connection.
		{"connection lost at password prompt", modern, []string{"view"}, []uint32{adaptiveWindow, 8 << 20}, 2},
		// The relay has room for one tunnel and releases a closed one late.
		{"relay slot released late", legacy, []string{"view"}, []uint32{8 << 20}, 2},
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
			agent := &windowAgent{version: tc.version}
			agent.restartOnce.Store(tc.name == "connection lost before rejoin")
			s := grpc.NewServer(grpc.Creds(windowCredentials{credentials.NewTLS(serverTLS(42))}))
			agentpb.RegisterWendyAgentServiceServer(s, agent)
			agentpb.RegisterWendyVideoServiceServer(s, agent)
			tunnel := &fallbackTransportBroker{targets: map[int32]string{42: serve(s)}}
			var attempts, held atomic.Int32
			broker := grpc.NewServer(grpc.Creds(credentials.NewTLS(serverTLS(99))),
				grpc.StreamInterceptor(func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, handle grpc.StreamHandler) error {
					n := attempts.Add(1)
					if n == 1 && tc.name == "first tunnel refused" {
						return status.Error(codes.ResourceExhausted, "relay full")
					}
					// Opening the tunnel can take longer than the two-second
					// version check allows once the connection is up.
					if n == 1 && tc.name == "slow tunnel" {
						select {
						case <-time.After(2500 * time.Millisecond):
						case <-stream.Context().Done():
							return stream.Context().Err()
						}
					}
					if tc.name == "relay slot released late" {
						if held.Add(1) > 1 {
							held.Add(-1)
							return status.Error(codes.ResourceExhausted, "relay full")
						}
						defer time.AfterFunc(180*time.Millisecond, func() { held.Add(-1) })
					}
					return handle(srv, stream)
				}))
			cloudpb.RegisterTunnelBrokerServiceServer(broker, tunnel)
			auth := &config.AuthConfig{CloudGRPC: serve(broker), Certificates: []config.CertificateInfo{operator}}
			asset := cloudAssetFixture(42, "camera")
			target := cloudDiscoveryDevice{cloudAssetMetadata: asset, legacy: asset, key: "42"}
			resolveCameraTargetFn = func(ctx context.Context, _ ...resolveOption) (*SelectedDevice, error) {
				c, err := connectCloudDiscoveryTransport(ctx, auth, target, auth.CloudGRPC)
				if tc.name == "connection lost at password prompt" && err == nil {
					// The prompt is announced on stderr. Drop the connection
					// there and return once the viewer has seen it end.
					agent.needLogin.Store(true)
					t.Setenv("WENDY_CAMERA_PASSWORD", "secret")
					prevStderr := terminaloutput.Stderr
					t.Cleanup(func() { terminaloutput.Stderr = prevStderr })
					terminaloutput.Stderr = writerFunc(func(line string) {
						if !strings.Contains(line, "needs a login") {
							return
						}
						agent.mu.Lock()
						agent.last.Close()
						agent.mu.Unlock()
						for c.Conn.GetState() == connectivity.Ready && ctx.Err() == nil {
							time.Sleep(10 * time.Millisecond)
						}
					})
				}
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
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			if err := cmd.ExecuteContext(ctx); err != nil {
				t.Fatal(err)
			}
			agent.mu.Lock()
			got := fmt.Sprint(agent.windows)
			agent.mu.Unlock()
			if want := fmt.Sprint(tc.windows); got != want {
				t.Errorf("stream windows = %s, want %s", got, want)
			}
			tunnel.mu.Lock()
			defer tunnel.mu.Unlock()
			if len(tunnel.opened) != tc.tunnels {
				t.Errorf("opened %d tunnels, want %d", len(tunnel.opened), tc.tunnels)
			}
		})
	}
}
