package commands

// The native desktop links this adapter, keeping discovery, authentication,
// certificate verification and cloud transport identical to the CLI.
import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/browserlogin"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudroster"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"

	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

type DesktopDevice = discovery.Target

func DesktopCloud(ctx context.Context) ([]DesktopDevice, error) {
	return cloudroster.Online(ctx)
}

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

// DesktopLogin starts an interactive native sign-in.
func DesktopLogin(ctx context.Context, development bool, openURL func(string)) error {
	return browserlogin.Interactive(ctx, development, openURL)
}
