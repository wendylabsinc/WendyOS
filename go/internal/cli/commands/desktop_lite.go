package commands

import (
	"context"
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/shared/deviceconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

var desktopConnectLite = func(ctx context.Context, provider *providers.MicroWendyProvider, device models.ExternalDevice) (*liteclient.WendyLiteClient, error) {
	return provider.ConnectSensorLinkContext(ctx, device)
}

func Transport() deviceconnect.Transport {
	t := deviceconnect.New(nil)
	t.Probes = NearbyProbes()
	t.DialNamed = nativeNamed
	t.DialDirect = nativeDirect
	t.DialLite = func(ctx context.Context, d models.ExternalDevice) (*liteclient.WendyLiteClient, error) {
		return desktopConnectLite(ctx, &providers.MicroWendyProvider{}, d)
	}
	return t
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

func DesktopConnectTarget(ctx context.Context, selector string) (*grpcclient.AgentConnection, *liteclient.WendyLiteClient, error) {
	return Transport().ConnectTarget(ctx, selector)
}
