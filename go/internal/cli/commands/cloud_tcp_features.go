package commands

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

type (
	cloudTCPFeatures = cloudrelay.TCPFeatures
	cloudTCPFlow     = cloudrelay.TCPFlow
)

const cloudTCPFeatureTimeout = cloudrelay.TCPFeatureTimeout

// WithCloudTCPFeatureProbe is cloudrelay.WithTCPFeatureProbe.
var WithCloudTCPFeatureProbe = cloudrelay.WithTCPFeatureProbe

func cloudTCPFeaturesFor(ctx context.Context, auth *config.AuthConfig, asset cloudDiscoveryDevice) *cloudTCPFeatures {
	g, shared := ctx.Value(tunnelContextKey{}).(*tunnelGeneration)
	if !shared || !cloudTunnelOnly(ctx) {
		return new(cloudTCPFeatures)
	}
	// The VPN owns its flow channels separately. Share only their observation
	// with the management probe for the same credential, asset and device.
	key, err := agentroute.ConnectionKey(auth, asset.key+"\x00"+cloudDiscoveryIdentity(auth, asset).IdentityKey())
	if err != nil {
		return new(cloudTCPFeatures)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return new(cloudTCPFeatures)
	}
	if existing := g.tcpFeatures[key]; existing != nil {
		return existing
	}
	if g.tcpFeatures == nil {
		g.tcpFeatures = make(map[string]*cloudTCPFeatures)
	}
	features := new(cloudTCPFeatures)
	g.tcpFeatures[key] = features
	return features
}
