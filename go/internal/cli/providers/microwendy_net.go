package providers

import (
	"context"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
)

type liteNetClient interface {
	GetNetStatus(time.Duration) (*litepb.WendyComNetStatus, error)
	SetNetConfig(*litepb.WendyComNetConfig, time.Duration) (*litepb.WendyComNetStatus, error)
	Close() error
}

var connectLiteNetClient = func(ctx context.Context, p *MicroWendyProvider, device models.ExternalDevice) (liteNetClient, error) {
	return p.connectClient(ctx, device)
}
var _ liteNetClient = (*liteclient.WendyLiteClient)(nil)

func (p *MicroWendyProvider) NetStatus(ctx context.Context, device models.ExternalDevice) (*litepb.WendyComNetStatus, error) {
	client, err := connectLiteNetClient(ctx, p, device)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	return client.GetNetStatus(10 * time.Second)
}

func (p *MicroWendyProvider) ConfigureNet(ctx context.Context, device models.ExternalDevice, update func(*litepb.WendyComNetConfig) error) (*litepb.WendyComNetStatus, error) {
	client, err := connectLiteNetClient(ctx, p, device)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	status, err := client.GetNetStatus(10 * time.Second)
	if err != nil {
		return nil, err
	}
	config := status.GetDesired()
	if config == nil {
		return nil, fmt.Errorf("device returned no saved Wendy Net settings; refusing to replace omitted settings")
	}
	if err := update(config); err != nil {
		return nil, err
	}
	// Old firmware ignores unknown protobuf fields. Never report a coded
	// profile applied unless the device explicitly advertises that support.
	profile := config.GetBleProfile()
	if profile != litepb.WendyComBleProfile_WENDY_COM_BLE_NORMAL &&
		(profile < 0 || profile > 2 || status.GetBleProfilesSupported()&(1<<uint32(profile)) == 0) {
		return nil, fmt.Errorf("the requested BLE profile is not supported by this firmware")
	}
	return client.SetNetConfig(config, 10*time.Second)
}
