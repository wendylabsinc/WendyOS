package mcp

import (
	"context"
	"sync"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
)

type embeddedRunKey struct{}

// Embedded starts the protocol in-process. The CLI-only agent updater is
// unavailable even if this host also configured a launcher for stdio.
// Close the server before releasing its device session.
func (s *mcpServer) Embedded(ctx context.Context) (*server.MCPServer, func(), error) {
	// The installer worker re-executes the current binary, which may be
	// a graphical application here. Never queue jobs or advise elevating it.
	s.installation.Start, s.installation.Resume = nil, nil
	s.pinEmbeddedProfile()
	srv, err := s.newProtocolServer()
	if err != nil {
		return nil, nil, err
	}
	// Removing the handler also excludes it from wendy_tools and prevents
	// a cached tools/call from invoking a CLI worker.
	srv.DeleteTools("device_update_agent")
	srv.Use(func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return next(context.WithValue(cloudrequest.WithLocalMCP(ctx), embeddedRunKey{}, true), req)
		}
	})
	life, cancel := context.WithCancel(ctx)
	stopApps := s.startContainerMCP(life, srv)
	var once sync.Once
	close := func() {
		once.Do(func() {
			cancel()
			stopApps()
			s.closeCloudTunnels()
			s.SetConn(nil)
		})
	}
	return srv, close, nil
}
