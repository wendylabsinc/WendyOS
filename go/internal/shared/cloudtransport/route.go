package cloudtransport

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
)

// Restart recovery explicitly requests a fresh channel. Keep the Cloud target
// identity even when the original route was LAN; a DHCP address is not identity.
func (c Client) reconnectable(ctx context.Context, auth *config.AuthConfig, asset Asset, brokerURL string) (*grpcclient.AgentConnection, error) {
	conn, err := c.preferLAN(ctx, auth, asset, brokerURL)
	if err != nil {
		return nil, err
	}
	conn.Reconnect = func(next context.Context) (*grpcclient.AgentConnection, error) {
		next = tunnelsession.Carry(next, ctx)
		return tunnelsession.Connect(next, auth, asset.identity(auth).IdentityKey(), conn, func(ctx context.Context) (*grpcclient.AgentConnection, error) {
			return c.reconnectable(ctx, auth, asset, brokerURL)
		})
	}
	return conn, nil
}

func (c Client) preferLAN(ctx context.Context, auth *config.AuthConfig, asset Asset, brokerURL string) (conn *grpcclient.AgentConnection, err error) {
	headStart := c.HeadStart
	if headStart == 0 {
		headStart = agentroute.HeadStart
	}
	candidatesFor := c.Candidates
	if candidatesFor == nil {
		candidatesFor = c.LocalCandidates
	}
	expected := asset.identity(auth)
	_, native := tunnelsession.FromContext(ctx)
	conn, err = agentroute.PreferLocal(ctx, agentroute.LANBudget, headStart, native,
		func(localCtx context.Context) *grpcclient.AgentConnection {
			candidates := candidatesFor(localCtx, asset, expected)
			if c.Debugf != nil {
				c.debugf("[tls-debug] LAN candidates for %s: %v\n", expected.IdentityKey(), candidates)
			}
			return c.RaceLocal(localCtx, candidates, auth.Certificates[0], expected)
		}, func(ctx context.Context) (*grpcclient.AgentConnection, error) {
			c.logf("Connecting to %s via cloud tunnel...", asset.name())
			return c.tunnel(ctx, auth, asset, brokerURL)
		}, func(local *grpcclient.AgentConnection) {
			local.Reconnect = func(next context.Context) (*grpcclient.AgentConnection, error) {
				return c.reconnect(tunnelsession.Carry(next, ctx), auth, asset, brokerURL)
			}
			c.logf("Connected to %s via LAN (%s).", asset.name(), local.Addr)
		})
	return conn, err
}

func (c Client) RaceLocal(ctx context.Context, candidates []string, cert config.CertificateInfo, expected certs.WendyIdentity) *grpcclient.AgentConnection {
	dial := c.DialLocal
	if dial == nil {
		dial = agentroute.DialLocal
	}
	return agentroute.RaceLocal(ctx, candidates, func(ctx context.Context, address string) (*grpcclient.AgentConnection, error) {
		conn, err := dial(ctx, address, cert, expected)
		if err != nil && c.Debugf != nil {
			c.debugf("[tls-debug] LAN candidate %s: %v\n", address, err)
		}
		return conn, err
	})
}
