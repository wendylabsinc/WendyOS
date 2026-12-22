package commands

import (
	"context"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/datagram"
	"google.golang.org/grpc"
)

func openDatagramSession(ctx context.Context, brokerConn *grpc.ClientConn, auth *config.AuthConfig, assetID int32) (*datagram.Session, error) {
	cloudCtx, err := cloudContext(ctx, auth)
	if err != nil {
		return nil, err
	}
	return datagram.OpenLegacy(cloudCtx, brokerConn, assetID)
}

// openDatagram selects the authorized v2 UDP path or the legacy broker path.
func (d cloudDiscoveryDevice) openDatagram(ctx context.Context, brokerConn *grpc.ClientConn, auth *config.AuthConfig, remotePort uint32) (datagram.Sender, error) {
	if d.legacy != nil {
		return openDatagramSession(ctx, brokerConn, auth, d.legacy.GetId())
	}
	signer, err := tunnelPrincipalSigner(auth)
	if err != nil {
		return nil, err
	}
	cloudCtx, err := cloudContext(ctx, auth)
	if err != nil {
		return nil, err
	}
	conn, err := dialCloudGRPC(auth)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	return datagram.OpenUDP(ctx, cloudCtx, conn, auth.CloudGRPC, os.Getenv("WENDY_CLOUD_GRANT_ISSUER"), d.key, remotePort, signer)
}
