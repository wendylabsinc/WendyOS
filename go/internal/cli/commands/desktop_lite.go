package commands

import (
	"context"
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudtransport"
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
		Probes: NearbyProbes(),
		Pinned: func(address string) bool {
			target := cliDial.NewTarget(cliDial.PinKeyForAddr(address), address)
			return target.Pinned() || target.Err() != nil
		},
		DialNamed:     nativeNamed,
		DialDirect:    nativeDirect,
		DialEnrolled:  nativeEnrolled,
		DialRecording: cloudtransport.Recording,
		DialLite: func(ctx context.Context, d models.ExternalDevice) (*liteclient.WendyLiteClient, error) {
			return desktopConnectLite(ctx, &providers.MicroWendyProvider{}, d)
		},
	}
}

var nativeCloudConnect = cloudconnect.Connect

func nativeNamed(ctx context.Context, selector string) (*grpcclient.AgentConnection, *models.ExternalDevice, bool, error) {
	// Native Cloud routes have their own renewal budget and no CLI callbacks.
	if target, matched, err := cloudsession.ParseSelector(selector); matched {
		if err != nil {
			return nil, nil, true, err
		}
		route, err := nativeCloudConnect(ctx, target)
		if err != nil {
			return nil, nil, true, err
		}
		return route.Agent, route.Lite, true, nil
	}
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
	target := cliDial.NewTarget(cliDial.PinKeyForAddr(selector), selector)
	if target.Err() != nil {
		return nil, target.Err()
	}
	target.RequiresMTLS = true
	key := "lan:" + selector
	if target.Expected != nil {
		key = target.Expected.IdentityKey()
	}
	return tunnelsession.Connect(ctx, auth, key, nil, func(ctx context.Context) (*grpcclient.AgentConnection, error) {
		target.Candidates = cliDial.ResolveAddrCandidates(ctx, selector)
		if len(target.Candidates) > 0 {
			target.Addr = target.Candidates[0]
		}
		conn, _, err := cliDial.WithCerts(ctx, target, auth.Certificates)
		return conn, err
	})
}

func DesktopConnectTarget(ctx context.Context, selector string) (*grpcclient.AgentConnection, *liteclient.WendyLiteClient, error) {
	return Transport().ConnectTarget(ctx, selector)
}
