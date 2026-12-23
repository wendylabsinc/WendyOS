package mcp

import (
	"context"
	"fmt"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/datagram"
	"google.golang.org/grpc"
)

func mcpOpenDatagramSession(ctx context.Context, brokerConn *grpc.ClientConn, auth *config.AuthConfig, assetID int32) (*datagram.Session, error) {
	cloudCtx, err := mcpCloudContext(ctx, auth)
	if err != nil {
		return nil, err
	}
	return datagram.OpenLegacy(cloudCtx, brokerConn, assetID)
}
func mcpDatagramOpenError(err error, device string) error {
	out := datagram.OpenError(err, device)
	if id := cloudrequest.ErrorCorrelationID(err); id != "" {
		out = fmt.Errorf("%w (correlation id: %s)", out, id)
	}
	return out
}

// openDatagram selects the authorized v2 UDP path or the legacy broker path.
func (d mcpCloudDevice) openDatagram(ctx context.Context, brokerConn *grpc.ClientConn, auth *config.AuthConfig, remotePort uint32) (datagram.Sender, error) {
	if !d.isV2 {
		return mcpOpenDatagramSession(ctx, brokerConn, auth, d.legacyID)
	}
	signer, err := mcpTunnelPrincipalSigner(auth)
	if err != nil {
		return nil, err
	}
	cloudCtx, err := mcpCloudContext(ctx, auth)
	if err != nil {
		return nil, err
	}
	conn, err := d.profile.dialCloudGRPC(auth)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	return datagram.OpenUDP(ctx, cloudCtx, conn, auth.CloudGRPC, os.Getenv("WENDY_CLOUD_GRANT_ISSUER"), d.key, remotePort, signer)
}
