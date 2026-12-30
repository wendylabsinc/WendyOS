package commands

import (
	"context"
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

// DesktopAppTunnelConnector retains the identities from the original connection
// for later app tunnel renewal, even if another login replaces its saved session.
func DesktopAppTunnelConnector(original *grpcclient.AgentConnection) func(context.Context, string) (*grpcclient.AgentConnection, error) {
	operator := cloudaccess.AppTunnelOperator(original.CertInfo)
	pin := cloudaccess.AppTunnelIdentity{Operator: operator}
	if observed, ok := original.ObservedServerIdentity(); ok {
		pin.Device = &observed
	}
	return func(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
		if pin.Operator == "" {
			return nil, errors.New("cannot identify the original Cloud app tunnel operator")
		}
		return DesktopConnectTunnel(context.WithValue(ctx, cloudaccess.AppTunnelIdentityKey{}, pin), selector)
	}
}

func requireAppTunnelDevice(ctx context.Context, auth *config.AuthConfig, asset cloudDiscoveryDevice) error {
	pin, ok := ctx.Value(cloudaccess.AppTunnelIdentityKey{}).(cloudaccess.AppTunnelIdentity)
	if ok && pin.Device != nil && !pin.Device.SameEntity(cloudDiscoveryIdentity(auth, asset)) {
		return errors.New("Cloud app tunnel device identity changed; reselect the device")
	}
	return nil
}
