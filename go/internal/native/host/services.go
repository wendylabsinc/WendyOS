// Package host binds the product's remaining command adapters at process
// startup. Keep this dependency out of reusable backends and standalone SDKs.
package host

import (
	"context"

	"github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/internal/cli/commands"
	"github.com/wendylabsinc/wendy/go/internal/shared/browserlogin"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudroster"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
)

// Services uses the existing saved-account, TLS and device-selection policy.
type Services struct{}

func (Services) Nearby(ctx context.Context) ([]discovery.Target, error) {
	return commands.Transport().Nearby(ctx)
}

func (Services) Cloud(ctx context.Context) ([]discovery.Target, error) {
	return cloudroster.Online(ctx)
}

func (Services) Login(ctx context.Context, development bool, open func(string)) (browserlogin.Selection, error) {
	return browserlogin.Native(ctx, development, open)
}

func (Services) EmbeddedMCP(ctx context.Context) (*server.MCPServer, func(), error) {
	return commands.MCPServices().Embedded(ctx)
}

func (Services) ConnectTarget(ctx context.Context, selector string) (*grpcclient.AgentConnection, *liteclient.WendyLiteClient, error) {
	return commands.Transport().ConnectTarget(ctx, selector)
}

func (Services) ConnectSecureLAN(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	return commands.Transport().ConnectSecureLAN(ctx, selector)
}

func (Services) ConnectTunnel(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	return commands.Transport().ConnectTunnel(ctx, selector)
}

func (Services) RecordingConnect(ctx context.Context, selector string, secure bool) (*grpcclient.AgentConnection, error) {
	return commands.Transport().RecordingConnect(ctx, selector, secure)
}
