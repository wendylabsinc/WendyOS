package commands

import (
	"context"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/privatealias"
	"github.com/wendylabsinc/wendy/go/internal/shared/privateconnect"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func parsePrivateDeviceAlias(value string) (privatealias.Alias, bool, error) {
	return privatealias.Parse(value)
}

func privateAliasRefusal(format string, args ...any) error {
	return agentdial.RefuseIdentity(format, args...)
}

var privateAliasResolver = func() privateconnect.Resolver {
	return privateconnect.Resolver{
		Prepare: prepareDefaultCloudCertificate,
		ConnectCloud: func(ctx context.Context, auth *config.AuthConfig, asset *cloudpbv2.Asset) (*grpcclient.AgentConnection, error) {
			return connectDefaultCloudAssetV2Fn(ctx, auth, asset, os.Getenv("WENDY_BROKER_URL"))
		},
		EnforcePin: enforceDevicePinAt,
		Dialer:     cliDial,
		Offline: func(auth *config.AuthConfig, asset *cloudpbv2.Asset, label string) error {
			return cloudSelectorMissError(auth, asset.GetId(), "tenant", label, nil,
				[]cloudDiscoveryDevice{{cloudAssetMetadata: asset, v2: asset, key: asset.GetId()}})
		},
	}
}

func connectPrivateDeviceAlias(ctx context.Context, value string, _ bool) (*SelectedDevice, bool, error) {
	route, matched, err := privateAliasResolver().Connect(ctx, value)
	return fromRoute(route), matched, err
}
