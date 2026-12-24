package commands

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/shared/deviceconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

func TestDesktopCloudLiteUsesWendyComInsteadOfAgent(t *testing.T) {
	t.Setenv("WENDY_AGENT_SOCKET", "")
	oldSelect := connectCloudDeviceSelectorFn
	t.Cleanup(func() { connectCloudDeviceSelectorFn = oldSelect })
	const asset = "7791d76e-a942-4a8e-b582-063d063b5623"
	const tenant = "8a53be77-2a69-464f-8f73-83643fe0beaa"
	device := models.ExternalDevice{ID: "wendy-lite:cloud:" + asset, ProviderKey: "wendy-lite", DisplayName: "esp-camera-01", ConnectionInfo: map[string]string{"type": "Cloud", "assetId": asset, "tenantId": tenant}}
	connectCloudDeviceSelectorFn = func(_ context.Context, selector cloudDeviceSelector) (*SelectedDevice, error) {
		if selector.TenantUUID != tenant {
			t.Fatal("lost selected tenant")
		}
		return &SelectedDevice{External: &device, Provider: &providers.MicroWendyProvider{}}, nil
	}
	expected := liteclient.NewWendyLiteClient()
	transport := deviceconnect.New(nil)
	transport.DialNamed = testCommandRoute
	transport.DialLite = func(ctx context.Context, got models.ExternalDevice) (*liteclient.WendyLiteClient, error) {
		if got.ProviderKey != "wendy-lite" || got.ID != device.ID || got.ConnectionInfo["assetId"] != asset {
			t.Fatal("changed selected Lite target")
		}
		return expected, nil
	}
	agent, lite, err := transport.ConnectTarget(context.Background(), "cloud://cloud.example:443/tenant/"+tenant+"/asset/"+asset)
	if err != nil || agent != nil || lite != expected {
		t.Fatalf("connection = %v, %v, %v", agent, lite, err)
	}
	// The separate VPN/HTTP adapter must retain its agent-only restriction.
	if _, err := transport.ConnectAgent(context.Background(), "cloud://cloud.example:443/tenant/"+tenant+"/asset/"+asset); err == nil {
		t.Fatal("Lite accepted as an agent tunnel")
	}
}

// testCommandRoute supplies the command tests' stubbed Cloud roster and
// dialers to the real noninteractive transport.
func testCommandRoute(ctx context.Context, selector string) (*grpcclient.AgentConnection, *models.ExternalDevice, bool, error) {
	picked, matched, err := connectNamedDeviceSelector(ctx, selector, true)
	if err != nil || !matched {
		return nil, nil, matched, err
	}
	if picked.Agent != nil {
		return picked.Agent, nil, true, nil
	}
	if _, ok := picked.Provider.(*providers.MicroWendyProvider); !ok || picked.External == nil {
		picked.Close()
		return nil, nil, true, errors.New("missing Wendy Lite provider")
	}
	return nil, picked.External, true, nil
}
