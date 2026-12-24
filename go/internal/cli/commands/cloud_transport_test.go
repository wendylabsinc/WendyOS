package commands

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudtransport"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

const (
	tunneledKeepalivePing       = cloudtransport.TunneledKeepalivePing
	tunneledKeepaliveACKTimeout = cloudtransport.TunneledKeepaliveACKTimeout
)

var (
	dialDesktopLocal           = agentroute.DialLocal
	connectCloudAgentTransport = cloudtransport.ConnectAgentTransport
	errHeldSignInExpired       = cloudtransport.ErrHeldSignInExpired
)

func cloudTCPFeaturesFor(ctx context.Context, auth *config.AuthConfig, a cloudDiscoveryDevice) *cloudTCPFeatures {
	return cloudtransport.FeaturesFor(ctx, auth, a.transportAsset())
}
