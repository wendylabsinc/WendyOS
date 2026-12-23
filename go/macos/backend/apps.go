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
	"github.com/wendylabsinc/wendy/go/internal/twinclient"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// OpenApp uses the agent's declared HTTP entitlement, never an arbitrary port
// supplied by the UI. Tunnels belong to the selected device session.
func (b *Backend) OpenApp(app string, session uint64) (string, error) {
	ctx, done := b.begin()
	defer done()
	conn, err := b.connection(session)
	if err != nil {
		return "", err
	}
	apps, err := listDesktopApps(ctx, conn)
	if err != nil {
		return "", err
	}
	var port, mcpPort uint32
	for _, candidate := range apps {
		if candidate.GetAppName() != app {
			continue
		}
		if candidate.GetRunningState() != pb.AppRunningState_RUNNING {
			return "", fmt.Errorf("start %s before opening its webpage", app)
		}
		port, mcpPort = candidate.GetHttpPort(), candidate.GetMcpPort()
		break
	}
	if port == 0 || port > 65535 {
		return "", fmt.Errorf("%s has no valid HTTP entitlement", app)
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
			return "", fmt.Errorf("device has no browser-accessible address")
		}
		return (&url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(int(port))), Path: "/"}).String(), nil
	}
	forwardCtx, cancel := context.WithCancel(b.life)
	retained := false
	defer func() {
		if !retained {
			cancel()
		}
	}()
	if prior := b.appForwards[port]; app == TwinAppID && prior != nil && prior.mcpPort != mcpPort {
		// A gateway upgrade can add the entitlement within the same device session.
		prior.Close()
		delete(b.appForwards, port)
	}
	if forward := b.appForwards[port]; forward != nil && forward.dial != nil {
		dial = forward.dial
	} else if strings.HasPrefix(b.deviceSelector, "cloud://") && conn.RegistryDialer != nil && conn.AppDialer == nil && app != TwinAppID {
		// Capture the account generation before any delayed app request.
		if b.appTunnelContext != nil {
			forwardCtx = b.appTunnelContext(forwardCtx)
		}
		dial = renewingAppTunnel(forwardCtx, b.deviceSelector, conn, commands.DesktopAppTunnelConnector(conn), time.Now)
	}
	if dial != nil {
		// Binding a local listener does not prove the remote app is reachable.
		// Report admission and connection errors before opening the browser,
		// including when reusing a listener from an earlier successful open.
		probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		remote, err := dial(probeCtx, int(port))
		if err == nil {
			_ = remote.Close()
		}
		cancel()
		if err != nil {
			return "", fmt.Errorf("cannot open %s on the selected device's port %d: %w", app, port, err)
		}
	}
	if forward := b.appForwards[port]; forward != nil {
		return forward.url, nil
	}
	// A loopback listener lets the normal browser use mesh/cloud without a
	// system-wide VPN. Keep the existing authenticated device transport.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	forward := &appForward{mcpPort: mcpPort, listener: listener, cancel: cancel, url: "http://" + listener.Addr().String() + "/", dial: dial}
	if b.appForwards == nil {
		b.appForwards = make(map[uint32]*appForward)
	}
	b.appForwards[port] = forward
	retained = true
	if dial == nil || app == TwinAppID && mcpPort != 0 {
		var transport http.RoundTripper
		if app == TwinAppID {
			// Swift and the Go bridge share this session-local endpoint. Authorize
			// actions through the app MCP entitlement, keeping room reads and live
			// media on the existing authenticated twin transport.
			legacy := &http.Transport{IdleConnTimeout: 30 * time.Second, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dial(ctx, int(port))
			}}
			context.AfterFunc(forwardCtx, legacy.CloseIdleConnections)
			transport = twinclient.Transport{Containers: conn.ContainerService, HTTP: legacy}
		} else {
			transport, err = deviceChatTransport(conn, port)
			if err != nil {
				forward.Close()
				delete(b.appForwards, port)
				return "", err
			}
		}
		proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: "wendy-device"})
		}, Transport: transport, FlushInterval: -1}
		var handler http.Handler = proxy
		if app == TwinAppID {
			handler = http.NewCrossOriginProtection().Handler(proxy)
		}
		forward.server = &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second,
			BaseContext: func(net.Listener) context.Context { return forwardCtx }}
		if app == TwinAppID {
			protocols := new(http.Protocols)
			protocols.SetHTTP1(true)
			protocols.SetUnencryptedHTTP2(true)
			forward.server.Protocols = protocols
		}
		go func() { _ = forward.server.Serve(listener) }()
		return forward.url, nil
	}
	go forward.serve(forwardCtx, func(ctx context.Context) (net.Conn, error) { return dial(ctx, int(port)) })
	return forward.url, nil
}

type appForward struct {
	mcpPort  uint32
	listener net.Listener
	cancel   context.CancelFunc
	url      string
	server   *http.Server
	dial     func(context.Context, int) (net.Conn, error)
}

func (f *appForward) Close() {
	f.cancel()
	if f.server != nil {
		_ = f.server.Close()
	}
	_ = f.listener.Close()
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
