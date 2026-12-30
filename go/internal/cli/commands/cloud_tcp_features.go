package commands

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
)

type (
	cloudTCPFeatures = cloudrelay.TCPFeatures
	cloudTCPFlow     = cloudrelay.TCPFlow
)

const cloudTCPFeatureTimeout = cloudrelay.TCPFeatureTimeout

// WithCloudTCPFeatureProbe is cloudrelay.WithTCPFeatureProbe.
var WithCloudTCPFeatureProbe = cloudrelay.WithTCPFeatureProbe

func cloudTCPFeaturesFor(ctx context.Context, auth *config.AuthConfig, asset cloudDiscoveryDevice) *cloudTCPFeatures {
	g, shared := tunnelsession.FromContext(ctx)
	if !shared || !cloudTunnelOnly(ctx) {
		return new(cloudTCPFeatures)
	}
	return g.Features(auth, asset.key, cloudDiscoveryIdentity(auth, asset).IdentityKey())
}
