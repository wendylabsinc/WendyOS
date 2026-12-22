package commands

import (
	"context"
	"errors"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/deviceconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
)

var desktopConnectLite = func(ctx context.Context, provider *providers.MicroWendyProvider, device models.ExternalDevice) (*liteclient.WendyLiteClient, error) {
	return provider.ConnectSensorLinkContext(ctx, device)
}

func Transport() deviceconnect.Transport {
	return deviceconnect.Transport{
		Probes:        NearbyProbes(),
		Pinned:        func(address string) bool { return newDialTarget(pinKeyForAddr(address), address).pinned() },
		DialNamed:     nativeNamed,
		DialDirect:    nativeDirect,
		DialEnrolled:  nativeEnrolled,
		DialRecording: nativeRecording,
		DialLite: func(ctx context.Context, d models.ExternalDevice) (*liteclient.WendyLiteClient, error) {
			return desktopConnectLite(ctx, &providers.MicroWendyProvider{}, d)
		},
	}
}

func nativeNamed(ctx context.Context, selector string) (*grpcclient.AgentConnection, *models.ExternalDevice, bool, error) {
	ctx = context.WithValue(nativeDialContext(ctx), detachedJSONRunKey{}, true)
	picked, matched, err := connectNamedDeviceSelector(robotRuntimePromptContext(ctx, true), selector, true)
	if err != nil || !matched {
		return nil, nil, matched, err
	}
	if picked.Agent != nil {
		return picked.Agent, nil, true, nil
	}
	if _, ok := picked.Provider.(*providers.MicroWendyProvider); !ok || picked.External == nil {
		picked.Close()
		return nil, nil, true, errors.New("selected device has no supported desktop transport")
	}
	return nil, picked.External, true, nil
}

func nativeEnrolled(ctx context.Context, selector string, auth *config.AuthConfig) (*grpcclient.AgentConnection, error) {
	target := newDialTarget(pinKeyForAddr(selector), selector)
	target.RequiresMTLS = true
	key := "lan:" + selector
	if target.Expected != nil {
		key = target.Expected.IdentityKey()
	}
	return tunnelsession.Connect(ctx, auth, key, nil, func(ctx context.Context) (*grpcclient.AgentConnection, error) {
		target.Candidates = resolveAddrCandidates(ctx, selector)
		if len(target.Candidates) > 0 {
			target.Addr = target.Candidates[0]
		}
		conn, _, err := dialAgentLadderWithCerts(ctx, target, auth.Certificates)
		return conn, err
	})
}

func nativeRecording(ctx context.Context, auth *config.AuthConfig, id string) (*grpcclient.AgentConnection, error) {
	devices, err := listCloudDiscoveryDevices(ctx, auth, true)
	if err != nil {
		return nil, err
	}
	for _, d := range devices {
		if d.key == id {
			return d.connect(ctx, auth, os.Getenv("WENDY_BROKER_URL"))
		}
	}
	return nil, errors.New("this recording device is offline or unavailable")
}

func DesktopConnectTarget(ctx context.Context, selector string) (*grpcclient.AgentConnection, *liteclient.WendyLiteClient, error) {
	return Transport().ConnectTarget(ctx, selector)
}
