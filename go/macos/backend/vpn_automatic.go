package backend

import (
	"context"
	"errors"
	"github.com/wendylabsinc/wendy/go/internal/cli/commands"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	"github.com/wendylabsinc/wendy/go/vpn"
)

func newAutomaticVPN() (*vpn.Automatic, vpn.Config, error) {
	return vpn.NewAutomatic(discoverVPNDevices, openVPNInternet, func(routes []vpn.Route) vpn.Transport {
		return newVPNProbes(routes, commands.DesktopConnectTunnel)
	})
}
func discoverVPNDevices(ctx context.Context) ([]vpn.Candidate, error) {
	snapshot, err := sessionbroker.ReadOperatorDirectoryAutomatic(ctx)
	if err != nil {
		return nil, err
	}
	if snapshot.State != "ready" {
		return nil, errors.New("mesh directory unavailable")
	}
	devices := make([]vpn.Candidate, 0, len(snapshot.Devices))
	for _, d := range snapshot.Devices {
		devices = append(devices, vpn.Candidate{Selector: d.Selector, Name: d.Name, Metric: d.Metric, InternetSharing: d.InternetSharing})
	}
	return devices, nil
}
