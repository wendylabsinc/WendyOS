package commands

// The native desktop links this adapter, keeping discovery, authentication,
// certificate verification and cloud transport identical to the CLI.
import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
)

type DesktopDevice = discovery.Target

func DesktopConnect(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	return Transport().ConnectAgent(ctx, selector)
}
func DesktopConnectTunnel(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	return Transport().ConnectTunnel(ctx, selector)
}
func cloudTunnelOnly(ctx context.Context) bool {
	return tunnelsession.TunnelOnly(ctx)
}
func DesktopRecordingConnect(ctx context.Context, selector string, secure bool) (*grpcclient.AgentConnection, error) {
	return Transport().RecordingConnect(ctx, selector, secure)
}
func DesktopConnectSecureLAN(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	return Transport().ConnectSecureLAN(ctx, selector)
}
