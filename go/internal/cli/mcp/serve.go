package mcp

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// Start adapts an MCP server to the foreground CLI process.
func Start(ctx context.Context, srv interface {
	ServeLocal(context.Context, io.Reader, io.Writer) error
}) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return srv.ServeLocal(ctx, os.Stdin, os.Stdout)
}
