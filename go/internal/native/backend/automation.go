package backend

import (
	"errors"
	"github.com/wendylabsinc/wendy/go/hardware"
	"github.com/wendylabsinc/wendy/go/internal/shared/pairing"

	"github.com/wendylabsinc/wendy/go/campaign"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func (b *Backend) Pairings(session uint64, cameras bool) (hardware.Pairings, error) {
	if session == 0 {
		return hardware.Pairings{}, errors.New("select a device first")
	}
	ctx, conn, done, err := b.deviceRPC(session)
	if err != nil {
		return hardware.Pairings{}, err
	}
	defer done()
	if cameras {
		return pairing.Cameras(ctx, conn)
	}
	return b.pairingPolicy.Sensors(ctx, conn)
}
func (b *Backend) PairSensor(session uint64, id string, remove bool) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return errors.New("select a device first")
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	return b.pairingPolicy.PairSensor(ctx, conn, id, remove)
}
func (b *Backend) PairIPCamera(session uint64, id uint32, username, password string, remove bool) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return errors.New("select a device first")
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	return pairing.PairCamera(ctx, conn, id, username, password, remove)
}
func (b *Backend) Campaigns(session uint64) ([]campaign.Campaign, error) {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return nil, errors.New("select a device first")
	}
	conn, err := b.connection(session)
	if err != nil {
		return nil, err
	}
	return campaign.List(ctx, conn.DataService)
}
func (b *Backend) CampaignSources(session uint64) ([]*pb.DataSource, error) {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return nil, errors.New("select a device first")
	}
	conn, err := b.connection(session)
	if err != nil {
		return nil, err
	}
	r, err := conn.DataService.Sources(ctx, &pb.DataSourcesRequest{})
	if err != nil {
		return nil, err
	}
	return r.GetSources(), nil
}
func (b *Backend) DeployCampaign(session uint64, input campaign.Input) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return errors.New("select a device first")
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	return campaign.Deploy(ctx, conn.DataService, conn.AgentService, savedAccounts().CampaignRegistration(conn), input)
}
