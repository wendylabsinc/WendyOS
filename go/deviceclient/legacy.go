package deviceclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"

	"github.com/wendylabsinc/wendy/go/internal/cli/clouddefaults"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"google.golang.org/grpc"
)

// Legacy connects to installations still registered with numeric Cloud IDs.
type Legacy struct {
	broker *grpc.ClientConn
	auth   config.AuthConfig
}

func NewLegacy(endpoint string, org int32, user, certPEM, key, chain string) (*Legacy, error) {
	leaves, err := certs.ParseCertsFromPEM([]byte(certPEM))
	if err != nil || len(leaves) == 0 {
		return nil, errors.New("invalid legacy operator certificate")
	}
	id, ok, err := certs.IdentityFromCert(leaves[0])
	if err != nil || !ok || id.OrgID != org || id.EntityType != certs.EntityUser || user != id.EntityID {
		return nil, errors.New("legacy operator identity differs from configured account")
	}
	auth := config.AuthConfig{CloudGRPC: endpoint, Certificates: []config.CertificateInfo{{OrganizationID: int(org), UserID: user, PemCertificate: certPEM, PemPrivateKey: key, PemCertificateChain: chain}}}
	broker, err := clouddefaults.DialBroker(&auth, endpoint)
	if err != nil {
		return nil, err
	}
	return &Legacy{broker: broker, auth: auth}, nil
}
func (l *Legacy) Close() error { return l.broker.Close() }

// DialPort opens a broker tunnel to the device port. Like
// net.Dialer.DialContext, ctx bounds only the dial.
func (l *Legacy) DialPort(ctx context.Context, asset string, port uint32) (net.Conn, error) {
	return clouddefaults.DetachedTunnel(ctx, func(ctx context.Context) (net.Conn, error) { return l.openPort(ctx, asset, port) })
}

func (l *Legacy) openPort(ctx context.Context, asset string, port uint32) (net.Conn, error) {
	id, err := strconv.ParseInt(asset, 10, 32)
	if err != nil || id <= 0 {
		return nil, errors.New("invalid legacy asset")
	}
	authCtx, err := cloudsession.Context(ctx, &l.auth, nil)
	if err != nil {
		return nil, err
	}
	return clouddefaults.OpenBrokerTunnel(authCtx, l.broker, int32(id), port)
}
func (l *Legacy) Agent(ctx context.Context, asset string) (*grpc.ClientConn, error) {
	return l.AgentPort(ctx, asset, 50052)
}

// AgentPort opens an authenticated agent on its configured service port.
func (l *Legacy) AgentPort(ctx context.Context, asset string, port uint32) (*grpc.ClientConn, error) {
	cert := l.auth.Certificates[0]
	identity, err := certs.ParseIdentityURN(fmt.Sprintf("urn:wendy:org:%d:asset:%s", cert.OrganizationID, asset))
	if err != nil {
		return nil, err
	}
	target, options := agentOptions(&identity, func(c context.Context) (net.Conn, error) { return l.openPort(c, asset, port) })
	conn, err := grpcclient.ConnectWithTLSExpecting(ctx, target, &cert, nil, &identity, options...)
	if err != nil {
		return nil, err
	}
	return conn.Conn, nil
}
