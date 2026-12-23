package twin

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twincapture"
	"github.com/wendylabsinc/wendy/go/world/gateway"
)

// WorldOptions enables the separately configured signed simulation service in
// this twin process. An empty ConfigPath keeps the existing twin behavior.
// Ready receives the actual World address after initialization and must not
// block. It does not certify the presence of observations or an executor.
type WorldOptions struct {
	ConfigPath string
	// MCPAddress configures a dedicated loopback listener for entitled action calls.
	MCPAddress string
	Ready      func(string)
}

// ServeWithWorld runs the room, MCP and optional signed World listeners with
// the same lifetime. World uses its own identities and storage.
func (s *Server) ServeWithWorld(ctx context.Context, listener net.Listener, options WorldOptions) error {
	if listener == nil {
		return errors.New("digital twin listener required")
	}
	defer listener.Close()
	if ctx == nil {
		return errors.New("digital twin context required")
	}
	if s.Store == nil {
		return errors.New("digital twin room store required")
	}
	roomRecorder, err := parseRoomCapture(os.Getenv(roomCaptureEnv))
	if err != nil {
		return err
	}
	socket := os.Getenv("WENDY_DATA_SOCKET")
	if roomRecorder != nil && (s.Conn == nil || socket == "") {
		return errors.New("Go2 room recording requires the gateway and episode-write sockets")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.Context = ctx
	var world *gateway.Service
	var worldDone <-chan struct{}
	if options.ConfigPath != "" {
		var err error
		world, err = gateway.StartWithOptions(ctx, options.ConfigPath, gateway.Options{StateBoundaries: []gateway.StateBoundary{{Directory: s.Store.directory, Subdirectory: "world"}}})
		if err != nil {
			return fmt.Errorf("start World service: %w", err)
		}
		defer world.Close()
		done := make(chan struct{})
		worldDone = done
		go func() { _ = world.Wait(); close(done) }()
		if options.Ready != nil {
			options.Ready(world.Address())
		}
	}
	s.capture = twincapture.New(filepath.Join(s.Store.directory, "robot-captures"), os.Getenv("WENDY_DATA_STREAM_DIR"))
	defer s.capture.Close()
	// Bridge multiplexes its room feeds over the loopback HTTP/2 tunnel.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{Protocols: protocols, Handler: s.Handler(), BaseContext: func(net.Listener) context.Context { return ctx }, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}
	httpDone := make(chan error, 2)
	var mcpServer *http.Server
	if options.MCPAddress != "" {
		mcpListener, err := net.Listen("tcp", options.MCPAddress)
		if err != nil {
			return fmt.Errorf("start twin MCP listener: %w", err)
		}
		defer mcpListener.Close()
		mcpServer = &http.Server{Handler: s.ActionMCPHandler(), BaseContext: server.BaseContext, ReadHeaderTimeout: server.ReadHeaderTimeout, IdleTimeout: server.IdleTimeout}
		go func() { httpDone <- mcpServer.Serve(mcpListener) }()
	}
	mappingDone := make(chan struct{})
	if roomRecorder != nil {
		done := make(chan struct{})
		go func() { defer close(done); roomRecorder.run(ctx, s, socket) }()
		defer func() { cancel(); <-done }()
	}
	go func() { defer close(mappingDone); s.RunMapping() }()
	go func() { httpDone <- server.Serve(listener) }()
	var result error
	select {
	case <-ctx.Done():
	case result = <-httpDone:
		if errors.Is(result, http.ErrServerClosed) {
			result = nil
		}
	case <-worldDone:
		result = world.Wait()
		if result == nil && ctx.Err() == nil {
			result = errors.New("World service stopped unexpectedly")
		}
	}
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if err := server.Shutdown(shutdown); err != nil {
		_ = server.Close()
		result = errors.Join(result, err)
	}
	if mcpServer != nil {
		if err := mcpServer.Shutdown(shutdown); err != nil {
			_ = mcpServer.Close()
			result = errors.Join(result, err)
		}
	}
	<-mappingDone
	if world != nil {
		result = errors.Join(result, world.Close())
	}
	return result
}
