package backend

import (
	"context"

	"github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
)

// Services supplies product identity, transport selection and the local tool
// catalog. A backend and its child sessions share one set of policies. The
// caller owns the returned connections and the embedded server's close hook.
type Services interface {
	Nearby(ctx context.Context) ([]discovery.Target, error)
	Cloud(ctx context.Context) ([]discovery.Target, error)
	Login(ctx context.Context, development bool, open func(string)) error
	EmbeddedMCP(ctx context.Context) (*server.MCPServer, func(), error)
	ConnectTarget(ctx context.Context, selector string) (*grpcclient.AgentConnection, *liteclient.WendyLiteClient, error)
	ConnectSecureLAN(ctx context.Context, selector string) (*grpcclient.AgentConnection, error)
	ConnectTunnel(ctx context.Context, selector string) (*grpcclient.AgentConnection, error)
	RecordingConnect(ctx context.Context, selector string, secure bool) (*grpcclient.AgentConnection, error)
	AppTunnelConnector(original *grpcclient.AgentConnection) func(context.Context, string) (*grpcclient.AgentConnection, error)
}
