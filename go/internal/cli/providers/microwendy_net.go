package providers

import (
	"context"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/mesh"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
)

type liteNetClient interface {
	mesh.LiteClient
	Close() error
}

var connectLiteNetClient = func(ctx context.Context, p *MicroWendyProvider, device models.ExternalDevice) (liteNetClient, error) {
	return p.connectClient(ctx, device)
}
var _ liteNetClient = (*liteclient.WendyLiteClient)(nil)

func (p *MicroWendyProvider) NetStatus(ctx context.Context, device models.ExternalDevice) (*litepb.WendyComNetStatus, error) {
	return p.withLiteNetClient(ctx, device, func(client liteNetClient) (*litepb.WendyComNetStatus, error) {
		return client.GetNetStatus(10 * time.Second)
	})
}

func (p *MicroWendyProvider) ConfigureNet(ctx context.Context, device models.ExternalDevice, update func(*litepb.WendyComNetConfig) error) (*litepb.WendyComNetStatus, error) {
	return p.withLiteNetClient(ctx, device, func(client liteNetClient) (*litepb.WendyComNetStatus, error) {
		return mesh.EditLite(ctx, client, update)
	})
}

func (p *MicroWendyProvider) ApplyNet(ctx context.Context, device models.ExternalDevice, update mesh.Update) (*litepb.WendyComNetStatus, error) {
	return p.withLiteNetClient(ctx, device, func(client liteNetClient) (*litepb.WendyComNetStatus, error) {
		return mesh.ConfigureLite(ctx, client, update)
	})
}

func (p *MicroWendyProvider) withLiteNetClient(ctx context.Context, device models.ExternalDevice, run func(liteNetClient) (*litepb.WendyComNetStatus, error)) (*litepb.WendyComNetStatus, error) {
	client, err := connectLiteNetClient(ctx, p, device)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	return run(client)
}
