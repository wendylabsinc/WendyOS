package backend

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/commands"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

type appAccess uint8

const (
	browserAccess appAccess = iota
	previewAccess
)

type appEndpoint struct {
	url       string
	transport http.RoundTripper
}

// OpenApp uses the agent's declared HTTP entitlement, never an arbitrary port
// supplied by the UI. Tunnels belong to the selected device session.
func (b *Backend) OpenApp(app string, session uint64) (string, error) {
	endpoint, err := b.openApp(app, session, browserAccess)
	return endpoint.url, err
}

func (b *Backend) openApp(app string, session uint64, access appAccess) (appEndpoint, error) {
	ctx, done := b.begin()
	defer done()
	conn, err := b.connection(session)
	if err != nil {
		return appEndpoint{}, err
	}
	apps, err := listDesktopApps(ctx, conn)
	if err != nil {
		return appEndpoint{}, err
	}
	var port uint32
	for _, candidate := range apps {
		if candidate.GetAppName() != app {
			continue
		}
		if candidate.GetRunningState() != pb.AppRunningState_RUNNING {
			return appEndpoint{}, fmt.Errorf("start %s before opening its webpage", app)
		}
		port = candidate.GetHttpPort()
		break
	}
	if port == 0 || port > 65535 {
		return appEndpoint{}, fmt.Errorf("%s has no valid HTTP entitlement", app)
	}
	managedModel := app == fmt.Sprintf("sh.wendy.models.ollama.%d", port)
	dial := conn.RegistryDialer
	if conn.AppDialer != nil {
		// Mesh app ports use the selected agent's authenticated app stream.
		// The registry dialer reaches auxiliary host sockets, not app ingress.
		appDial := conn.AppDialer
		dial = func(ctx context.Context, port int) (net.Conn, error) {
			return appDial(ctx, uint16(port))
		}
	}
	if app == TwinAppID {
		dial = func(ctx context.Context, _ int) (net.Conn, error) { return dialTwin(ctx, conn) }
	}
	if dial == nil && !managedModel && app != TwinAppID {
		host := strings.Trim(conn.Host, "[]")
		if host == "" || strings.HasPrefix(host, "unix:") {
			return appEndpoint{}, fmt.Errorf("device has no browser-accessible address")
		}
		address := &url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(int(port))), Path: "/"}
		return appEndpoint{url: address.String()}, nil
	}
	forward := b.appForwards[port]
	if forward == nil {
		life, cancel := context.WithCancel(b.life)
		if strings.HasPrefix(b.deviceSelector, "cloud://") && conn.RegistryDialer != nil && conn.AppDialer == nil && app != TwinAppID {
			// Capture the account generation before any delayed app request.
			if b.appTunnelContext != nil {
				life = b.appTunnelContext(life)
			}
			dial = renewingAppTunnel(life, b.deviceSelector, conn, commands.DesktopAppTunnelConnector(conn), time.Now)
		}
		forward = &appForward{life: life, cancel: cancel, dial: dial}
	}
	var endpoint appEndpoint
	if access == previewAccess && forward.dial != nil {
		// A real request checks reachability. Dial the authorized port directly
		// so net/http can reuse the connection and report any reconnect error.
		if forward.preview == nil {
			forward.preview = newPreviewTransport(forward.life, func(ctx context.Context) (net.Conn, error) {
				return forward.dial(ctx, int(port))
			})
		}
		endpoint = appEndpoint{url: fmt.Sprintf("http://127.0.0.1:%d/", port), transport: forward.preview}
	} else {
		endpoint.url, err = forward.openBrowser(ctx, conn, app, port)
		if err != nil {
			if b.appForwards[port] == nil {
				forward.Close()
			}
			return appEndpoint{}, err
		}
	}
	if b.appForwards == nil {
		b.appForwards = make(map[uint32]*appForward)
	}
	b.appForwards[port] = forward
	return endpoint, nil
}

func appOpenError(app, port string, err error) error {
	return fmt.Errorf("cannot open %s on the selected device's port %s: %w", app, port, err)
}

func (f *appForward) openBrowser(ctx context.Context, conn *grpcclient.AgentConnection, app string, port uint32) (string, error) {
	if f.dial != nil {
		// Binding a local listener does not prove the remote app is reachable.
		// Report admission and connection errors before opening the browser,
		// including when reusing a listener from an earlier successful open.
		probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		remote, err := f.dial(probeCtx, int(port))
		if err == nil {
			_ = remote.Close()
		}
		cancel()
		if err != nil {
			return "", appOpenError(app, strconv.Itoa(int(port)), err)
		}
	}
	if f.listener != nil {
		return f.url, nil
	}
	// A loopback listener lets the normal browser use mesh/cloud without a
	// system-wide VPN. Keep the existing authenticated device transport.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	f.listener, f.url = listener, "http://"+listener.Addr().String()+"/"
	if f.dial == nil {
		transport, err := deviceChatTransport(conn, port)
		if err != nil {
			return "", err
		}
		proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: "wendy-device"})
		}, Transport: transport, FlushInterval: -1}
		f.server = &http.Server{Handler: proxy, ReadHeaderTimeout: 10 * time.Second,
			BaseContext: func(net.Listener) context.Context { return f.life }}
		go func() { _ = f.server.Serve(listener) }()
		return f.url, nil
	}
	go f.serve(f.life, func(ctx context.Context) (net.Conn, error) { return f.dial(ctx, int(port)) })
	return f.url, nil
}

type appForward struct {
	life     context.Context
	preview  *http.Transport
	listener net.Listener
	cancel   context.CancelFunc
	url      string
	server   *http.Server
	dial     func(context.Context, int) (net.Conn, error)
}

func (f *appForward) Close() {
	f.cancel()
	if f.preview != nil {
		f.preview.CloseIdleConnections()
	}
	if f.server != nil {
		_ = f.server.Close()
	}
	if f.listener != nil {
		_ = f.listener.Close()
	}
}
func (f *appForward) serve(ctx context.Context, dial func(context.Context) (net.Conn, error)) {
	for {
		local, err := f.listener.Accept()
		if err != nil {
			return
		}
		go forwardAppConnection(ctx, local, dial)
	}
}
func forwardAppConnection(ctx context.Context, local net.Conn, dial func(context.Context) (net.Conn, error)) {
	defer local.Close()
	stopLocal := context.AfterFunc(ctx, func() { _ = local.Close() })
	defer stopLocal()
	remote, err := dial(ctx)
	if err != nil {
		return
	}
	defer remote.Close()
	stopRemote := context.AfterFunc(ctx, func() { _ = remote.Close() })
	defer stopRemote()
	done := make(chan struct{}, 2)
	copyStream := func(dst, src net.Conn) {
		_, err := io.Copy(dst, src)
		half, canHalfClose := dst.(interface{ CloseWrite() error })
		if err != nil || !canHalfClose || half.CloseWrite() != nil {
			_ = dst.Close()
		}
		done <- struct{}{}
	}
	go copyStream(remote, local)
	go copyStream(local, remote)
	<-done
	select {
	case <-done:
	case <-ctx.Done():
		_ = local.Close()
		_ = remote.Close()
		<-done
	}
}
