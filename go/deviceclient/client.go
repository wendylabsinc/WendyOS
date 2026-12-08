// Package deviceclient connects services to enrolled devices through Wendy Cloud.
// The caller owns credential storage and renewal. Each client represents one
// tenant and one snapshot of an exported Wendy login.
package deviceclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/clouddefaults"
	"github.com/wendylabsinc/wendy/go/internal/cli/cloudunenroll"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
)

// Client owns the authenticated Cloud channel. Close it after closing any
// device connections that may still need to redial through it.
type Client struct {
	cloud       *grpc.ClientConn
	tenant      string
	certificate config.CertificateInfo
	sign        func([]byte) ([]byte, error)
	verifier    *cloudrelay.Verifier
}

// newClient takes an immutable snapshot for gRPC's per-call token callback.
func newClient(auth config.AuthConfig, tenant string) (*Client, error) {
	auth.Certificates = append([]config.CertificateInfo(nil), auth.Certificates...)
	if tenant == "" || len(auth.Certificates) == 0 || auth.Certificates[0].TenantUUID() != tenant {
		return nil, errors.New("Wendy login belongs to a different tenant or lacks a certificate")
	}
	if auth.OAuthIssuer == "" || auth.APIKey == "" || auth.DPoPPrivateKey == "" {
		return nil, errors.New("a DPoP-bound Wendy login is required")
	}
	cert := auth.Certificates[0]
	if cert.PemPrivateKey == "" {
		cert.PemPrivateKey = auth.DPoPPrivateKey
	}
	for _, value := range []string{auth.APIKey, auth.DPoPPrivateKey, cert.PemPrivateKey} {
		if strings.HasPrefix(value, "keychain:") {
			return nil, errors.New("Wendy login must contain exported credentials")
		}
	}
	sign, err := cloudrelay.PrincipalSigner(cert.PemCertificate, []byte(cert.PemPrivateKey))
	if err != nil {
		return nil, err
	}
	issuer, err := cloudrelay.Issuer(auth.CloudGRPC, "")
	if err != nil {
		return nil, err
	}
	cloud, err := cloudsession.Dial(&auth, func(ctx context.Context, a *config.AuthConfig) error {
		expires, err := time.Parse(time.RFC3339, a.OAuthExpiresAt)
		if err != nil || !time.Now().Before(expires) {
			return errors.New("Wendy access token has expired")
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	return &Client{cloud: cloud, tenant: tenant, certificate: cert, sign: sign, verifier: &cloudrelay.Verifier{Issuer: issuer}}, nil
}

func (c *Client) Close() error { return c.cloud.Close() }

// DialPort opens a verified broker grant for the requested device service.
func (c *Client) DialPort(ctx context.Context, asset string, port uint32) (net.Conn, error) {
	service, err := cloudrelay.PortService("tcp", port)
	if err != nil {
		return nil, err
	}
	return cloudrelay.OpenTCP(ctx, ctx, c.cloud, c.verifier, asset, service, c.sign)
}

// Agent returns an mTLS gRPC connection pinned to the enrollment identity
// returned by authenticated Cloud inventory. The caller closes the connection.
func (c *Client) Agent(ctx context.Context, asset string) (*grpc.ClientConn, error) {
	return c.AgentPort(ctx, asset, 50052)
}

// AgentPort opens an authenticated agent on its configured service port.
func (c *Client) AgentPort(ctx context.Context, asset string, port uint32) (*grpc.ClientConn, error) {
	record, err := cloudpb.NewAssetServiceClient(c.cloud).GetAsset(ctx, &cloudpb.GetAssetRequest{Id: asset})
	if err != nil {
		return nil, fmt.Errorf("get cloud asset: %w", err)
	}
	identity, err := cloudunenroll.DeviceIdentity(record, asset, c.tenant)
	if err != nil {
		return nil, err
	}
	agent, err := grpcclient.ConnectWithTLSExpecting(ctx, "passthrough:///cloud-device", &c.certificate, nil, identity, clouddefaults.TunnelDialer(func(dialCtx context.Context) (net.Conn, error) { return c.DialPort(dialCtx, asset, port) }))
	if err != nil {
		return nil, err
	}
	return agent.Conn, nil
}
