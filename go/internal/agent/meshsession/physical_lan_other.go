//go:build !linux

package meshsession

import (
	"context"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/udpmessage"
	"go.uber.org/zap"
)

func NewPhysicalLANClient(*localmesh.Credentials, *udpmessage.Manager) (*Client, error) {
	return nil, ErrNoRoute
}
func ServePhysicalLAN(context.Context, *localmesh.Credentials, Authorizer, *udpmessage.Manager, func() bool, *zap.Logger) {
}
