package commands

import (
	"context"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
)

func TestConnectNamedDeviceSelectorSimulatorUART(t *testing.T) {
	const selector = "sim-uart:127.0.0.1:42234"
	device, matched, err := connectNamedDeviceSelector(context.Background(), selector, true)
	if err != nil || !matched || device.External == nil || device.External.ConnectionType() != "sim-uart" || device.Selector != selector {
		t.Fatalf("resolved %s = %+v, %t, %v", selector, device, matched, err)
	}
	if _, ok := shouldOfferLiteReinstall(&providers.AppRequirementsUnsupportedError{}, *device.External, true); ok {
		t.Fatal("a simulated UART must never offer physical device installation")
	}
	if _, matched, err := connectNamedDeviceSelector(context.Background(), "sim-uart:192.0.2.1:1234", true); !matched || err == nil {
		t.Fatalf("invalid selector fell through to device discovery: matched %t, err %v", matched, err)
	}
}
