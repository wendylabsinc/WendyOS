package backend

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type webAgent struct {
	pb.UnimplementedWendyContainerServiceServer
}

type appHalfCloseConn struct{ net.Conn }

func (appHalfCloseConn) CloseWrite() error { return nil }

func TestAppForwardClosesTunnelOnCopyError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	local, client := net.Pipe()
	defer client.Close()
	_ = local.Close() // A read error on the forwarder side, rather than client EOF.
	remote, app := net.Pipe()
	defer app.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		forwardAppConnection(ctx, local, func(context.Context) (net.Conn, error) {
			return appHalfCloseConn{remote}, nil
		})
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("app forward kept a failed socket open")
	}
}

func (webAgent) ListContainers(_ *pb.ListContainersRequest, stream grpc.ServerStreamingServer[pb.ListContainersResponse]) error {
	for _, app := range []*pb.AppContainer{
		{AppName: "web", HttpPort: 8080, RunningState: pb.AppRunningState_RUNNING},
		{AppName: "stopped", HttpPort: 8080},
		{AppName: "no-http", RunningState: pb.AppRunningState_RUNNING},
		{AppName: "invalid-port", HttpPort: 65536, RunningState: pb.AppRunningState_RUNNING},
	} {
		if err := stream.Send(&pb.ListContainersResponse{Container: app}); err != nil {
			return err
		}
	}
	return nil
}
func webBackend(t *testing.T) *Backend {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	pb.RegisterWendyContainerServiceServer(server, webAgent{})
	go server.Serve(listener)
	t.Cleanup(func() { server.Stop(); listener.Close() })
	conn, err := grpc.NewClient("passthrough:///fixture", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	b := newTestBackend()
	b.conn = grpcclient.NewFromConn(conn)
	b.life, b.stop = context.WithCancel(context.Background())
	b.session = 3
	t.Cleanup(func() { b.Shutdown() })
	return b
}
func TestOpenAppLANAndEntitlementValidation(t *testing.T) {
	b := webBackend(t)
	for _, host := range []string{"device.local", "192.168.1.2", "2001:db8::1", "fe80::1%en0"} {
		b.conn.Host = host
		address, err := b.OpenApp("web", 3)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(address)
		if err != nil || u.Scheme != "http" || u.Hostname() != host || u.Port() != "8080" {
			t.Fatalf("URL = %q, %v", address, err)
		}
	}
	for _, app := range []string{"stopped", "no-http", "missing", "invalid-port"} {
		if _, err := b.OpenApp(app, 3); err == nil {
			t.Fatalf("opened %s", app)
		}
	}
	if _, err := b.OpenApp("web", 2); err == nil {
		t.Fatal("accepted stale session")
	}
}
func TestOpenAppTunnelReusesPortAndClosesWithSession(t *testing.T) {
	for _, transport := range []string{"cloud", "mesh", "mesh-with-registry"} {
		t.Run(transport, func(t *testing.T) {
			testOpenAppTunnel(t, transport)
		})
	}
}

func TestOpenAppReportsTunnelFailureWithoutFallingBack(t *testing.T) {
	for _, transport := range []string{"cloud", "mesh"} {
		t.Run(transport, func(t *testing.T) {
			b := webBackend(t)
			denied := errors.New("app port is not published")
			dial := func(context.Context, int) (net.Conn, error) { return nil, denied }
			if transport == "cloud" {
				b.conn.RegistryDialer = dial
			} else {
				b.conn.AppDialer = func(ctx context.Context, port uint16) (net.Conn, error) {
					return dial(ctx, int(port))
				}
				b.conn.RegistryDialer = func(context.Context, int) (net.Conn, error) {
					t.Error("retried denied app access through the registry transport")
					return nil, net.ErrClosed
				}
			}
			address, err := b.OpenApp("web", 3)
			if address != "" || !errors.Is(err, denied) || !strings.Contains(err.Error(), "8080") {
				t.Fatalf("OpenApp = %q, %v", address, err)
			}
			if len(b.appForwards) != 0 {
				t.Fatal("failed open left a local listener")
			}
		})
	}
}

func testOpenAppTunnel(t *testing.T, transport string) {
	t.Helper()
	b := webBackend(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/page" || r.URL.RawQuery != "a=1" {
			t.Errorf("lost request URL: %v", r.URL)
		}
		io.WriteString(w, "device webpage")
	}))
	defer upstream.Close()
	dial := func(ctx context.Context, port int) (net.Conn, error) {
		if port != 8080 {
			t.Errorf("dialed undeclared port %d", port)
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", strings.TrimPrefix(upstream.URL, "http://"))
	}
	if transport == "cloud" {
		b.conn.RegistryDialer = dial
	} else {
		b.conn.Host = "mesh://selected-device"
		b.conn.AppDialer = func(ctx context.Context, port uint16) (net.Conn, error) {
			return dial(ctx, int(port))
		}
		if transport == "mesh-with-registry" {
			b.conn.RegistryDialer = func(context.Context, int) (net.Conn, error) {
				t.Error("app request used the registry transport")
				return nil, net.ErrClosed
			}
		}
	}
	address, err := b.OpenApp("web", 3)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := b.OpenApp("web", 3); err != nil || again != address {
		t.Fatalf("did not reuse tunnel: %s %v", again, err)
	}
	u, _ := url.Parse(address)
	if u.Hostname() != "127.0.0.1" {
		t.Fatalf("listener is not loopback: %s", address)
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	response, err := client.Get(address + "page?a=1")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || string(body) != "device webpage" {
		t.Fatalf("body = %q, %v", body, err)
	}
	idle, err := net.DialTimeout("tcp", u.Host, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	if err := b.Disconnect(); err != nil {
		t.Fatal(err)
	}
	idle.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := idle.Read(make([]byte, 1)); err == nil {
		t.Fatal("idle browser connection survived disconnect")
	} else if e, ok := err.(net.Error); ok && e.Timeout() {
		t.Fatal("disconnect did not close idle connection")
	}
	if _, err := client.Get(address); err == nil {
		t.Fatal("listener survived device disconnect")
	}
}
