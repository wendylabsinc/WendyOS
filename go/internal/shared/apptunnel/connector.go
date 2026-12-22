package apptunnel

import (
	"context"
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

// Connector opens a fresh device transport for one cloud selector.
type Connector func(context.Context, string) (*grpcclient.AgentConnection, error)

// PinnedConnector captures the original operator and verified device before
// the forward starts. The connector must honor this context when refreshing
// credentials and resolving the asset. Renewal never selects another account.
func PinnedConnector(original *grpcclient.AgentConnection, connect Connector) Connector {
	var pin cloudaccess.AppTunnelIdentity
	if original != nil {
		pin.Operator = cloudaccess.AppTunnelOperator(original.CertInfo)
		if observed, ok := original.ObservedServerIdentity(); ok {
			pin.Device = &observed
		}
	}
	return func(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
		if pin.Operator == "" {
			return nil, errors.New("cannot identify the original Cloud app tunnel operator")
		}
		if connect == nil {
			return nil, errors.New("device has no tunnel reconnect handler")
		}
		return connect(pin.Context(ctx), selector)
	}
}
