package commands

import (
	"context"
	"crypto/tls"
	"fmt"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteconnect"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
)

// liteCloudOSType identifies an asset enrolled as a Lite board. Such a board has no WendyOS agent to tunnel to: it is
// reached through Cloud's WendyCom relay instead.
const liteCloudOSType = accountops.LiteOS

func init() {
	providers.LiteTransport.Board = resolveLiteBoardIdentity
	providers.LiteTransport.Retry = func(port string, err error, next, limit int) {
		fmt.Fprintf(os.Stderr, "connecting to %s failed (%v), retrying (%d/%d)...\n", port, err, next, limit)
	}
}

// Only a terminal can prompt to choose among saved accounts.
func resolveLiteBoardIdentity(ctx context.Context, hardwareID string) (string, string, error) {
	return liteconnect.ResolveBoard(ctx, hardwareID, func() (*config.AuthConfig, error) {
		auth, _, err := resolveCloudUnenrollAuthFn("", "")
		return auth, err
	})
}

// isLiteCloudAsset reports whether Cloud lists asset as a Wendy Lite board.
func isLiteCloudAsset(asset *cloudpbv2.Asset) bool {
	return accountops.IsLite(asset)
}

// cloudLiteSelectedDevice targets a Wendy Lite asset through the Cloud relay.
// Nothing is dialled here: like its other transports, the Lite provider
// connects when a command uses the device. selector is the asset's cloud://
// default.
func cloudLiteSelectedDevice(auth *config.AuthConfig, asset *cloudpbv2.Asset, selector string) (*SelectedDevice, error) {
	selection, err := agentroute.CloudLite(auth, asset, selector)
	if err != nil {
		return nil, err
	}
	return fromRoute(selection), nil
}

// selectedAgent is the agent of a named target, for callers that need one. A
// Wendy Lite board picked through Cloud has none, so they refuse it rather
// than pass on a nil connection.
func selectedAgent(picked *SelectedDevice) (*grpcclient.AgentConnection, error) {
	if picked.Agent != nil {
		return picked.Agent, nil
	}
	if picked.External != nil {
		return nil, fmt.Errorf("%s is a Wendy Lite device; this command needs a WendyOS agent", picked.External.DisplayName)
	}
	return nil, fmt.Errorf("selected device has no WendyOS agent")
}

func dialLiteCloudBroker(ctx context.Context, auth *config.AuthConfig, endpoint string, tlsConfig *tls.Config) (*grpc.ClientConn, context.Context, error) {
	return liteconnect.DialBroker(ctx, auth, endpoint, tlsConfig)
}
