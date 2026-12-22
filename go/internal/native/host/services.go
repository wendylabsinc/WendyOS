// Package host binds the product's remaining command adapters at process
// startup. Keep this dependency out of reusable backends and standalone SDKs.
package host

import (
	"context"
	"github.com/wendylabsinc/wendy/go/internal/cli/commands"

	"github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
)

// Services uses the existing saved-account, TLS and device-selection policy.
type Services struct{}

func (Services) Nearby(ctx context.Context) ([]discovery.Target, error) {
	return commands.NearbyProbes().Collect(ctx)
}

func (Services) Cloud(ctx context.Context) ([]discovery.Target, error) {
	return commands.DesktopCloud(ctx)
}

func (Services) Login(ctx context.Context, development bool, open func(string)) error {
	return commands.DesktopLogin(ctx, development, open)
}

func (Services) EmbeddedMCP(ctx context.Context) (*server.MCPServer, func(), error) {
	return commands.DesktopEmbeddedMCP(ctx)
}

func (Services) ConnectTarget(ctx context.Context, selector string) (*grpcclient.AgentConnection, *liteclient.WendyLiteClient, error) {
	return commands.DesktopConnectTarget(ctx, selector)
}

func (Services) ConnectSecureLAN(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	return commands.DesktopConnectSecureLAN(ctx, selector)
}

func (Services) ConnectTunnel(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	return commands.DesktopConnectTunnel(ctx, selector)
}

func (Services) RecordingConnect(ctx context.Context, selector string, secure bool) (*grpcclient.AgentConnection, error) {
	return commands.DesktopRecordingConnect(ctx, selector, secure)
}

func (Services) AppTunnelConnector(original *grpcclient.AgentConnection) func(context.Context, string) (*grpcclient.AgentConnection, error) {
	return commands.DesktopAppTunnelConnector(original)
}
