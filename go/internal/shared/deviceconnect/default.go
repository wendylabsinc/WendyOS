package deviceconnect

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/buildpreflight"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudtransport"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/lanprobe"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/nearby"
	"github.com/wendylabsinc/wendy/go/internal/shared/privateconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
)

// Mirror the CLI registry's bounded, once-per-process availability checks.
// Only probe the specific optional provider whose key was requested.
func availability(check func(context.Context) bool) func() bool {
	return sync.OnceValue(func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return check(ctx)
	})
}

var dockerAvailable = availability(buildpreflight.DockerCLIAvailable)
var appleAvailable = availability(buildpreflight.DefaultApple().CLIAvailable)

func nativeProvider(name string) bool {
	switch name {
	case buildpreflight.DockerBuilder:
		return dockerAvailable()
	case buildpreflight.AppleBuilder:
		return appleAvailable()
	}
	return false
}

// New builds a noninteractive transport. Platforms without a local VM launcher
// pass nil. Named simulator requests then fail before any network fallback.
func New(simulator func(context.Context, string) (*agentroute.Selection, error)) Transport {
	return newTransport(simulator, sessionbroker.ReadOperatorDirectoryAutomatic, meshconnect.Target)
}

func newTransport(simulator func(context.Context, string) (*agentroute.Selection, error),
	directory func(context.Context) (sessionbroker.OperatorDirectory, error),
	mesh func(context.Context, string) (*agentroute.Selection, error),
) Transport {
	routes := Routes[*agentroute.Selection]{
		Private: privateconnect.Connect,
		BLE:     liteconnect.ResolveLiteBLESelector,
		Lite: func(selector string, external models.ExternalDevice) *agentroute.Selection {
			return &agentroute.Selection{Lite: &external, Selector: selector, PinKey: selector}
		},
		Mesh:      mesh,
		Cloud:     cloudconnect.Connect,
		Simulator: simulator,
		Directory: directory,
		Reserved:  nativeProvider,
	}
	return Transport{
		Probes: nearby.Probes{Agent: lanprobe.Probe{}.Resolve, SimulatorHostname: lanprobe.NewSimulator().Hostname},
		Pinned: func(address string) (bool, error) {
			target := agentdial.NewTarget(agentdial.PinKeyForAddr(address), address)
			return target.Pinned(), target.Err()
		},
		DialNamed: func(ctx context.Context, selector string) (*grpcclient.AgentConnection, *models.ExternalDevice, bool, error) {
			selected, matched, err := routes.Named(ctx, selector)
			if err != nil || !matched {
				return nil, nil, matched, err
			}
			if selected == nil {
				return nil, nil, true, errors.New("missing device connection")
			}
			return selected.Agent, selected.Lite, true, nil
		},
		DialDirect: func(ctx context.Context, address string) (*grpcclient.AgentConnection, error) {
			conn, _, err := agentdial.ConnectKeyed(ctx, address, "")
			return conn, err
		},
		DialEnrolled:  enrolled,
		DialRecording: cloudtransport.Recording,
		DialLite:      liteconnect.ConnectSensorLinkContext,
	}
}

func enrolled(ctx context.Context, selector string, auth *config.AuthConfig) (*grpcclient.AgentConnection, error) {
	target := agentdial.NewTarget(agentdial.PinKeyForAddr(selector), selector)
	// Never lease a pooled connection if pin storage could not be checked.
	if err := target.Err(); err != nil {
		return nil, err
	}
	target.RequiresMTLS = true
	key := "lan:" + selector
	if target.Expected != nil {
		key = target.Expected.IdentityKey()
	}
	return tunnelsession.Connect(ctx, auth, key, nil, func(ctx context.Context) (*grpcclient.AgentConnection, error) {
		target.Candidates = agentdial.ResolveAddrCandidates(ctx, selector)
		if len(target.Candidates) > 0 {
			target.Addr = target.Candidates[0]
		}
		conn, _, err := agentdial.WithCerts(ctx, target, auth.Certificates)
		return conn, err
	})
}
