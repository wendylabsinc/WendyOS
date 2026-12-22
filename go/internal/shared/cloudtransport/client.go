// Package cloudtransport opens authenticated WendyOS channels for a Cloud
// selection. A Cloud asset is an identity, not a requirement to relay traffic.
package cloudtransport

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudroster"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// Asset identifies exactly one Cloud roster entry, preserving its original ID type.
type Asset struct {
	Legacy *cloudpb.Asset
	V2     *cloudpbv2.Asset
}

func (a Asset) key() string {
	if a.Legacy != nil {
		return fmt.Sprint(a.Legacy.GetId())
	}
	return a.V2.GetId()
}

func (a Asset) name() string {
	if a.Legacy != nil {
		return a.Legacy.GetName()
	}
	return a.V2.GetName()
}

func (a Asset) address() string {
	if a.Legacy != nil {
		return a.Legacy.GetIpAddress()
	}
	return a.V2.GetIpAddress()
}

func (a Asset) identity(auth *config.AuthConfig) certs.WendyIdentity {
	return cloudroster.Identity(auth, a.key(), a.V2)
}

func (a Asset) selector(auth *config.AuthConfig) (string, error) {
	if a.Legacy != nil {
		return cloudroster.LegacySelector(auth, a.Legacy)
	}
	return accountops.AssetSelector(auth, a.V2)
}

func (a Asset) validate(auth *config.AuthConfig) error {
	if auth == nil || len(auth.Certificates) == 0 {
		return errors.New("missing Cloud identity")
	}
	if (a.Legacy == nil) == (a.V2 == nil) {
		return errors.New("expected exactly one Cloud asset")
	}
	if a.V2 != nil && accountops.IsLite(a.V2) {
		return fmt.Errorf("%s is a Wendy Lite device; it has no WendyOS agent to reach through a cloud tunnel", a.name())
	}
	return nil
}

// Client supplies per-caller presentation and transport policy. The zero
// value is the noninteractive client used by native applications.
type Client struct {
	// ExpiredLoginHint is optional host guidance for recovering from an expired login.
	ExpiredLoginHint string
	Logf, Debugf     func(string, ...any)
	Prepare          func(context.Context, *config.AuthConfig) error
	LANStream        func(context.Context, discovery.StreamOptions) <-chan discovery.LANEvent
	Candidates       func(context.Context, Asset, certs.WendyIdentity) []string
	DialLocal        func(context.Context, string, config.CertificateInfo, certs.WendyIdentity) (*grpcclient.AgentConnection, error)
	DialTunnel       func(context.Context, *config.AuthConfig, Asset, string) (*grpcclient.AgentConnection, error)
	HeadStart        time.Duration
}

func (c Client) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

func (c Client) debugf(format string, args ...any) {
	if c.Debugf != nil {
		c.Debugf(format, args...)
	}
}

func (c Client) tunnel(ctx context.Context, auth *config.AuthConfig, asset Asset, brokerURL string) (*grpcclient.AgentConnection, error) {
	if c.DialTunnel != nil {
		return c.DialTunnel(ctx, auth, asset, brokerURL)
	}
	return c.DialRelay(ctx, auth, asset, brokerURL)
}

// ConnectAsset connects to a legacy numeric asset.
func ConnectAsset(ctx context.Context, auth *config.AuthConfig, asset *cloudpb.Asset, brokerURL string) (*grpcclient.AgentConnection, error) {
	return Connect(ctx, auth, Asset{Legacy: asset}, brokerURL)
}

// ConnectAssetV2 connects to a UUID asset, retaining its enrolled device name.
func ConnectAssetV2(ctx context.Context, auth *config.AuthConfig, asset *cloudpbv2.Asset, brokerURL string) (*grpcclient.AgentConnection, error) {
	return Connect(ctx, auth, Asset{V2: asset}, brokerURL)
}

// Recording uses the supplied session's online devices without seeding pins.
func Recording(ctx context.Context, auth *config.AuthConfig, id string) (*grpcclient.AgentConnection, error) {
	roster, err := cloudroster.List(ctx, auth, true)
	if err != nil {
		return nil, err
	}
	for _, a := range roster.Legacy {
		if fmt.Sprint(a.GetId()) == id {
			return ConnectAsset(ctx, auth, a, os.Getenv("WENDY_BROKER_URL"))
		}
	}
	for _, a := range roster.V2 {
		if a.GetId() == id {
			return ConnectAssetV2(ctx, auth, a, os.Getenv("WENDY_BROKER_URL"))
		}
	}
	return nil, errors.New("this recording device is offline or unavailable")
}

// Connect uses the noninteractive client for a Cloud device.
func Connect(ctx context.Context, auth *config.AuthConfig, asset Asset, brokerURL string) (*grpcclient.AgentConnection, error) {
	return Client{}.Connect(ctx, auth, asset, brokerURL)
}

// Connect races local and Cloud routes unless a tunneled stream is required.
// A foreground session remembers the stable selector and owns shared channels.
func (c Client) Connect(ctx context.Context, auth *config.AuthConfig, asset Asset, brokerURL string) (*grpcclient.AgentConnection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := asset.validate(auth); err != nil {
		return nil, err
	}
	if tunnelsession.TunnelOnly(ctx) {
		c.logf("Connecting to %s via cloud tunnel...", asset.name())
		return c.tunnel(ctx, auth, asset, brokerURL)
	}
	if g, ok := tunnelsession.FromContext(ctx); ok {
		key := asset.identity(auth).IdentityKey()
		if selector, err := asset.selector(auth); err == nil {
			g.Devices.Remember(auth, selector, key)
		}
		return tunnelsession.Connect(ctx, auth, key, nil, func(ctx context.Context) (*grpcclient.AgentConnection, error) {
			return c.reconnectable(ctx, auth, asset, brokerURL)
		})
	}
	return c.preferLAN(ctx, auth, asset, brokerURL)
}

func (c Client) reconnect(ctx context.Context, auth *config.AuthConfig, asset Asset, brokerURL string) (*grpcclient.AgentConnection, error) {
	return WaitForRestart(ctx, asset.name(), asset.key(), func(ctx context.Context) (*grpcclient.AgentConnection, error) {
		return c.Connect(ctx, auth, asset, brokerURL)
	})
}

// WaitForRestart retries the same Cloud target while its agent re-registers.
func WaitForRestart(ctx context.Context, name, id string, connect func(context.Context) (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error) {
	conn, err := agentroute.AfterRestart(ctx, agentroute.RestartBudget, agentroute.RestartProbeBudget, time.Second, connect)
	if err != nil {
		return nil, fmt.Errorf("timed out waiting for %s (id=%s) to restart", name, id)
	}
	return conn, nil
}
