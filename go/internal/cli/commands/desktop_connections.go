package commands

import (
	"context"
	"fmt"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudtransport"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/terminaloutput"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
)

// A foreground account generation owns channels. Keys include the credential
// snapshot and verified target identity, so LAN and Cloud can share a channel
// without sharing trust between accounts, renewed credentials, or devices.
func desktopSessionConnection(ctx context.Context, auth *config.AuthConfig, target string, dial func(context.Context) (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error) {
	return tunnelsession.Connect(ctx, auth, target, nil, dial)
}

// desktopSessionFreshConnection replaces stale, the channel being recovered.
func desktopSessionFreshConnection(ctx context.Context, auth *config.AuthConfig, target string, stale *grpcclient.AgentConnection, dial func(context.Context) (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error) {
	return tunnelsession.Connect(ctx, auth, target, stale, dial)
}

func desktopExistingCloudConnection(ctx context.Context, auth *config.AuthConfig, selector string) (*grpcclient.AgentConnection, error) {
	return tunnelsession.Existing(ctx, auth, selector)
}

// The application calls the zero-value client. Keep terminal output, verbose
// diagnostics and the per-command certificate budget confined to CLI callers.
func cliCloudTransport() cloudtransport.Client {
	c := cloudtransport.Client{
		ExpiredLoginHint: "run 'wendy auth login' to sign in again",
		Prepare:          prepareDefaultCloudCertificate,
		Logf:             cliLogln,
		LANStream:        cloudLANStream,
		HeadStart:        cloudTunnelHeadStart,
		DialLocal:        desktopLocalDial,
	}
	if os.Getenv("WENDY_TLS_DEBUG") != "" {
		c.Debugf = func(format string, args ...any) { fmt.Fprintf(terminaloutput.Stderr, format, args...) }
	}
	if candidates := desktopLocalCandidates; candidates != nil {
		c.Candidates = func(ctx context.Context, asset cloudtransport.Asset, id certs.WendyIdentity) []string {
			return candidates(ctx, discoveryEntry(asset), id)
		}
	}
	if dial := desktopCloudDial; dial != nil {
		c.DialTunnel = func(ctx context.Context, auth *config.AuthConfig, asset cloudtransport.Asset, url string) (*grpcclient.AgentConnection, error) {
			return dial(ctx, auth, discoveryEntry(asset), url)
		}
	}
	return c
}

func discoveryEntry(asset cloudtransport.Asset) cloudDiscoveryDevice {
	if a := asset.Legacy; a != nil {
		return cloudDiscoveryDevice{cloudAssetMetadata: a, legacy: a, key: fmt.Sprint(a.GetId())}
	}
	return cloudDiscoveryDevice{cloudAssetMetadata: asset.V2, v2: asset.V2, key: asset.V2.GetId()}
}

var desktopLocalCandidates func(context.Context, cloudDiscoveryDevice, certs.WendyIdentity) []string
var desktopLocalDial = agentroute.DialLocal
var desktopCloudDial func(context.Context, *config.AuthConfig, cloudDiscoveryDevice, string) (*grpcclient.AgentConnection, error)
var cloudTunnelHeadStart = agentroute.HeadStart
var cloudLANStream = discovery.StreamLAN

func startCloudLANBrowse(ctx context.Context) (context.Context, context.CancelFunc) {
	return cliCloudTransport().StartLANBrowse(ctx)
}
func raceDesktopLocal(ctx context.Context, candidates []string, cert config.CertificateInfo, expected certs.WendyIdentity) *grpcclient.AgentConnection {
	return cliCloudTransport().RaceLocal(ctx, candidates, cert, expected)
}

const cloudLANBudget = agentroute.LANBudget
const desktopLocalCandidateLimit = agentroute.CandidateLimit
