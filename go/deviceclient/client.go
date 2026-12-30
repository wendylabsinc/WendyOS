// Package deviceclient connects services to enrolled devices through Wendy Cloud.
// The caller owns credential storage and renewal. Each client represents one
// tenant and one snapshot of an exported Wendy login.
package deviceclient

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/clouddefaults"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudunenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
)

// Client owns the authenticated Cloud channel. Close it after closing any
// device connections that may still need to redial through it.
type Client struct {
	cloud       *grpc.ClientConn
	releases    *cloudsession.ReleaseCatalog
	tenant      string
	certificate config.CertificateInfo
	sign        func([]byte) ([]byte, error)
	verifier    *cloudrelay.Verifier
}

// newClient takes an immutable snapshot for gRPC's per-call token callback.
func newClient(auth config.AuthConfig, tenant string) (*Client, error) {
	return newClientWithIssuer(auth, tenant, "")
}

func newClientWithIssuer(auth config.AuthConfig, tenant, relayIssuer string) (*Client, error) {
	auth.Certificates = append([]config.CertificateInfo(nil), auth.Certificates...)
	if tenant == "" || len(auth.Certificates) == 0 || auth.Certificates[0].TenantUUID() != tenant {
		return nil, errors.New("Wendy login belongs to a different tenant or lacks a certificate")
	}
	cert := auth.Certificates[0]
	if auth.OAuthIssuer == "" || auth.APIKey == "" || (auth.DPoPPrivateKey == "" && cert.OpaqueSigner == nil) {
		return nil, errors.New("a DPoP-bound Wendy login is required")
	}
	if cert.OpaqueSigner != nil && (auth.DPoPPrivateKey != "" || cert.PemPrivateKey != "") {
		return nil, errors.New("conflicting Wendy login keys")
	}
	if cert.PemPrivateKey == "" {
		cert.PemPrivateKey = auth.DPoPPrivateKey
	}
	for _, value := range []string{auth.APIKey, auth.DPoPPrivateKey, cert.PemPrivateKey} {
		if strings.HasPrefix(value, "keychain:") {
			return nil, errors.New("Wendy login must contain exported credentials")
		}
	}
	var sign func([]byte) ([]byte, error)
	var err error
	if cert.OpaqueSigner != nil {
		sign, err = cloudrelay.PrincipalSignerWithKey(cert.PemCertificate, cert.OpaqueSigner)
	} else {
		sign, err = cloudrelay.PrincipalSigner(cert.PemCertificate, []byte(cert.PemPrivateKey))
	}
	if err != nil {
		return nil, err
	}
	issuer, err := cloudrelay.Issuer(auth.CloudGRPC, relayIssuer)
	if err != nil {
		return nil, err
	}
	cloud, err := cloudsession.Dial(&auth, func(ctx context.Context, a *config.AuthConfig) error {
		expires, err := time.Parse(time.RFC3339, a.OAuthExpiresAt)
		if err != nil || !time.Now().Before(expires) {
			return ErrSignIn
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	return &Client{cloud: cloud, releases: cloudsession.NewReleaseCatalog(cloud, &auth, tenant), tenant: tenant, certificate: cert, sign: sign, verifier: &cloudrelay.Verifier{Issuer: issuer}}, nil
}

// ReleaseCatalog provides signed release creation and digest recording.
type ReleaseCatalog = cloudsession.ReleaseCatalog

// Releases uses this client's tenant and credentials. The returned catalog
// shares the Cloud connection and must not outlive its owner.
func (c *Client) Releases() *ReleaseCatalog { return c.releases }

func (c *Client) Close() error { return c.cloud.Close() }

// DialPort opens a verified broker grant for the requested device service.
// Like net.Dialer.DialContext, ctx bounds only the dial: the connection stays
// open until the caller closes it.
func (c *Client) DialPort(ctx context.Context, asset string, port uint32) (net.Conn, error) {
	return clouddefaults.DetachedTunnel(ctx, func(ctx context.Context) (net.Conn, error) { return c.openPort(ctx, asset, port) })
}

func (c *Client) openPort(ctx context.Context, asset string, port uint32) (net.Conn, error) {
	service, err := cloudrelay.PortService("tcp", port)
	if err != nil {
		return nil, err
	}
	return cloudrelay.OpenTCP(ctx, ctx, c.cloud, c.verifier, asset, service, c.sign)
}

// agentOptions uses an identity-specific target and allows a slow
// uplink the same connection setup time as the CLI.
func agentOptions(identity *certs.WendyIdentity, open func(context.Context) (net.Conn, error)) (string, []grpc.DialOption) {
	target := fmt.Sprintf("passthrough:///cloud-agent-%x", sha256.Sum256([]byte(identity.IdentityKey())))
	return target, []grpc.DialOption{clouddefaults.TunnelDialer(open), grpc.WithConnectParams(grpc.ConnectParams{Backoff: backoff.DefaultConfig, MinConnectTimeout: cloudrelay.ConnectionSetupTimeout})}
}

// Agent returns an mTLS gRPC connection pinned to the enrollment identity
// returned by authenticated Cloud inventory. The caller closes the connection.
func (c *Client) Agent(ctx context.Context, asset string) (*grpc.ClientConn, error) {
	return c.AgentPort(ctx, asset, 50052)
}

// AgentPort opens an authenticated agent on its configured service port.
func (c *Client) AgentPort(ctx context.Context, asset string, port uint32) (*grpc.ClientConn, error) {
	identity, err := c.agentIdentity(ctx, asset)
	if err != nil {
		return nil, err
	}
	agent, err := c.tunnelAgent(ctx, asset, port, identity)
	if err != nil {
		return nil, err
	}
	return agent.Conn, nil
}

func (c *Client) agentIdentity(ctx context.Context, asset string) (*certs.WendyIdentity, error) {
	record, err := cloudpb.NewAssetServiceClient(c.cloud).GetAsset(ctx, &cloudpb.GetAssetRequest{Id: asset})
	if err != nil {
		return nil, fmt.Errorf("get cloud asset: %w", err)
	}
	identity, err := cloudunenroll.DeviceIdentity(record, asset, c.tenant)
	if err != nil {
		return nil, err
	}
	return identity, nil
}

func (c *Client) tunnelAgent(ctx context.Context, asset string, port uint32, identity *certs.WendyIdentity) (*grpcclient.AgentConnection, error) {
	target, options := agentOptions(identity, func(dialCtx context.Context) (net.Conn, error) { return c.openPort(dialCtx, asset, port) })
	return grpcclient.ConnectIsolated(ctx, target, &c.certificate, identity, options...)
}
