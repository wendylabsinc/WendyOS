package agentroute

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/pintarget"
)

// DialLocal authenticates a LAN candidate against the selected device and
// requires a working agent before a local route can win a connection race.
func DialLocal(ctx context.Context, address string, cert config.CertificateInfo, expected certs.WendyIdentity) (*grpcclient.AgentConnection, error) {
	conn, err := grpcclient.ConnectWithTLSExpecting(ctx, address, &cert, pintarget.OpenPinStore(), &expected)
	if err != nil {
		return nil, err
	}
	if err := Probe(ctx, conn); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}
