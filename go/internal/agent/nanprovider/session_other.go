//go:build !linux

package nanprovider

import (
	"context"
	"errors"

	quic "github.com/quic-go/quic-go"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"go.uber.org/zap"
)

type LinkNode interface {
	AttachWithCost(context.Context, meshid.Device, *quic.Conn, uint16) error
}

const NANLinkCost uint16 = 512

type Provider struct {
	Limits      localmesh.CarrierLimits
	Credentials *localmesh.Credentials
	Node        LinkNode
	Selection   *localmesh.PeerSelection
	Logger      *zap.Logger
	// Status receives local setup readiness/failure, not peer reachability.
	// The optional callback must return promptly.
	Status func(localmesh.CarrierStatus)
}

func (Provider) Run(context.Context) error {
	return errors.New("NAN provider requires Linux")
}
