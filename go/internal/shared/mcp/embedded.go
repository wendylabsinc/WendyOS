package mcp

import (
	"context"
	"sync"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
)

type embeddedRunKey struct{}

// Embedded starts the same protocol and tool catalog without stdio or a child
// process. The caller must close it before releasing its device session.
func (s *mcpServer) Embedded(ctx context.Context) (*server.MCPServer, func(), error) {
	// The installer worker re-executes the current binary, which may be
	// a graphical application here. Never queue jobs or advise elevating it.
	s.installation.Start, s.installation.Resume = nil, nil
	s.pinEmbeddedProfile()
	srv, err := s.newProtocolServer()
	if err != nil {
		return nil, nil, err
	}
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
