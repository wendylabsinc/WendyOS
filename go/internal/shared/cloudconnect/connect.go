// Package cloudconnect resolves scoped Cloud selectors to authenticated agent
// routes or deferred Lite connections.
package cloudconnect

import (
	"context"
	"fmt"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudroster"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudtransport"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
)

// Resolver allows a caller to surface certificate warnings and explain an
// offline or unavailable selection in its own UI. Use Default for native apps.
type Resolver struct {
	Prepare func(context.Context, *config.AuthConfig) error
	Browse  func(context.Context) (context.Context, context.CancelFunc)
	Online  func(context.Context, *config.AuthConfig) (cloudroster.Roster, error)
	Dial    func(context.Context, *config.AuthConfig, cloudtransport.Asset, string) (*grpcclient.AgentConnection, error)
	Miss    func(context.Context, *config.AuthConfig, cloudsession.Selector, cloudroster.Roster) error
}

// Default resolves a Cloud selector without prompts or terminal output.
func Default() Resolver {
	return Resolver{
		Prepare: cloudaccess.PrepareDefaultCloudCertificate,
		Browse:  cloudtransport.StartLANBrowse,
		Dial:    cloudtransport.Connect,
		Online: func(ctx context.Context, auth *config.AuthConfig) (cloudroster.Roster, error) {
			roster, err := cloudroster.List(ctx, auth, true)
			if err == nil && len(roster.Legacy) > 0 {
				// Keep seeding the hostname pin cache on legacy roster lookups.
				// A saved UUID selector already carries the necessary scope.
				_ = roster.SeedPins(auth)
			}
			return roster, err
		},
	}
}

// Connect only opens a connection for the saved account and exact asset.
func Connect(ctx context.Context, selector cloudsession.Selector) (*agentroute.Selection, error) {
	return Default().Connect(ctx, selector)
}

// Connect revalidates the saved operator and target before leasing a channel.
func (r Resolver) Connect(ctx context.Context, selector cloudsession.Selector) (*agentroute.Selection, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	auth, err := selector.Auth(cfg)
	if err != nil {
		return nil, err
	}
	if err := r.Prepare(ctx, auth); err != nil {
		return nil, fmt.Errorf("preparing Cloud device certificate: %w", err)
	}
	// Renewal can reload the session. Recheck the operator and selected scope
	// before reusing a tunnel, listing any assets, or making a new connection.
	if err := cloudaccess.RequireAppTunnelOperator(ctx, auth); err != nil {
		return nil, err
	}
	if !selector.Matches(auth) {
		return nil, selector.MissingAuth()
	}
	key := selector.String()
	if conn, err := tunnelsession.Existing(ctx, auth, key); conn != nil || err != nil {
		if err != nil {
			return nil, err
		}
		return &agentroute.Selection{Agent: conn, Selector: key}, nil
	}
	ctx, cancel := r.Browse(ctx)
	defer cancel()
	roster, err := r.Online(ctx, auth)
	if err != nil {
		return nil, err
	}
	asset, ok := find(roster, selector)
	if !ok {
		if r.Miss != nil {
			if err := r.Miss(ctx, auth, selector, roster); err != nil {
				return nil, err
			}
		}
		return nil, fmt.Errorf("cloud asset %s is offline or unavailable", selector.AssetKey())
	}
	identity := cloudroster.Identity(auth, selector.AssetKey(), asset.V2)
	if err := cloudaccess.RequireAppTunnelDevice(ctx, identity); err != nil {
		return nil, err
	}
	if asset.V2 != nil && accountops.IsLite(asset.V2) {
		return agentroute.CloudLite(auth, asset.V2, key)
	}
	conn, err := r.Dial(ctx, auth, asset, os.Getenv("WENDY_BROKER_URL"))
	if err != nil {
		return nil, err
	}
	return &agentroute.Selection{Agent: conn, Selector: key}, nil
}

func find(roster cloudroster.Roster, selector cloudsession.Selector) (cloudtransport.Asset, bool) {
	if selector.TenantUUID != "" {
		for _, asset := range roster.V2 {
			if asset != nil && asset.GetId() == selector.AssetUUID {
				return cloudtransport.Asset{V2: asset}, true
			}
		}
	} else {
		for _, asset := range roster.Legacy {
			if asset != nil && asset.GetId() == selector.AssetID {
				return cloudtransport.Asset{Legacy: asset}, true
			}
		}
	}
	return cloudtransport.Asset{}, false
}
