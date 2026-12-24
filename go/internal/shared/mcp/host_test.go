package mcp

import (
	"context"
	"io"
	"testing"

	"github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/internal/shared/assets"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// New supplies the existing client bundle to legacy protocol fixtures.
func New(cfg *config.Config, connect ConnectFunc) *mcpServer {
	srv := NewServer(cfg, connect, assets.FS)
	// Device-list fixtures must never read a developer's running mesh router.
	// Tests of routed discovery install their own directory explicitly.
	srv.meshDirectoryFn = nil
	return srv
}
func embeddedSkillCatalog() (*skillCatalog, error) { return New(nil, nil).skillCatalog() }

var serveStdio func(*server.MCPServer) error

func serveStdioStreams(ctx context.Context, srv *server.MCPServer, in io.Reader, out io.Writer) error {
	catalog, err := embeddedSkillCatalog()
	if err != nil {
		return err
	}
	return serveStdioStreamsWithSkills(ctx, srv, in, out, catalog)
}

func TestStandaloneHostOwnsResourcesAndExecution(t *testing.T) {
	s := NewServer(&config.Config{}, nil, nil)
	if _, err := s.newProtocolServer(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.executeRunCommand(t.Context(), nil, commandTarget{}, 256); err == nil {
		t.Fatal("no launcher supplied")
	}
	s.SetCommandLauncher(func(_ context.Context, args, env []string, stdout, stderr io.Writer) error {
		_, err := io.WriteString(stdout, "fixture")
		return err
	})
	out, _, err := s.executeRunCommand(t.Context(), nil, commandTarget{}, 256)
	if err != nil || out != "fixture" {
		t.Fatalf("injected launcher: %q %v", out, err)
	}
}
