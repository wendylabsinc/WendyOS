package tunnelsession

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

type tunnelOnlyKey struct{}

// RequireTunnel prevents native RPC optimizations from substituting a
// LAN-only connection when the caller also needs tunneled TCP streams.
func RequireTunnel(ctx context.Context) context.Context {
	return context.WithValue(ctx, tunnelOnlyKey{}, true)
}

func TunnelOnly(ctx context.Context) bool {
	only, _ := ctx.Value(tunnelOnlyKey{}).(bool)
	return only
}

// Connect shares a channel within one credential generation or dials directly
// for stateless callers. Passing stale replaces a failed shared connection.
func Connect(ctx context.Context, auth *config.AuthConfig, target string, stale *grpcclient.AgentConnection, dial func(context.Context) (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error) {
	g, ok := FromContext(ctx)
	if !ok {
		return dial(ctx)
	}
	if g.Closed() {
		return nil, context.Canceled
	}
	return g.Devices.Connect(ctx, auth, target, stale, dial)
}

// Existing looks up an authenticated channel by its verified alias. An asset
// UUID alone cannot establish the device's PKI identity.
func Existing(ctx context.Context, auth *config.AuthConfig, selector string) (*grpcclient.AgentConnection, error) {
	g, ok := FromContext(ctx)
	if !ok || TunnelOnly(ctx) {
		return nil, nil
	}
	if g.Closed() {
		return nil, context.Canceled
	}
	return g.Devices.Lookup(ctx, auth, selector)
}
