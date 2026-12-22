// Package nearby combines LAN, USB and authenticated mesh discovery.
package nearby

import (
	"context"
	"runtime"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshstatus"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

// LANOptions keeps the cache, probe and simulator exclusion policy consistent
// between native scans and CLI pickers.
func LANOptions(probe discovery.LANProber, exclude discovery.LANFilter) discovery.StreamOptions {
	return discovery.StreamOptions{UseCache: true, Prober: probe, Exclude: exclude}
}

// Probes supplies the identity-aware agent dialer and loopback VM transport.
// Mesh targets must be dialed through the broker, never via their LAN address.
type Probes struct {
	Agent             discovery.LANProber
	SimulatorHostname func(context.Context, string, int) string
}

// Options is the LAN scan behind Nearby. Nearby ids key on
// the advertised identity. Omitting the probe identity keeps them stable
// when only some refreshes can verify the agent.
func (p Probes) Options(ctx context.Context) discovery.StreamOptions {
	filter := Simulators{Ask: p.SimulatorHostname}
	options := LANOptions(p.Agent, filter.SimulatorFilter(ctx))
	if p.Agent != nil {
		options.Prober = func(ctx context.Context, dev models.LANDevice) (models.LANDevice, error) {
			got, err := p.Agent(ctx, dev)
			got.PrincipalURI, got.TenantUUID = "", ""
			return got, err
		}
	}

	options.Supplemental = p.meshDiscoveryStream
	if runtime.GOOS == "ios" || runtime.GOOS == "android" {
		options.Supplemental = func(ctx context.Context) <-chan discovery.LANEvent {
			return p.mobileMeshDiscoveryStream(ctx, cloudaccess.PrepareDefaultCloudCertificate)
		}
	}
	return options
}

// Collect runs a bounded scan and merges authenticated broker targets with
// local sightings. The caller owns the lifetime of the probe context.
func (p Probes) Collect(ctx context.Context) ([]discovery.Target, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	return discovery.CollectTargets(ctx, p.Options(ctx), discovery.DiscoverLite, func(probe context.Context) []discovery.Target {
		snapshot, err := sessionbroker.ReadOperatorDirectory(probe)
		if err != nil {
			return nil
		}
		return meshstatus.Devices(snapshot)
	})
}
