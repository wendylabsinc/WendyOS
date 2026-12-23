package main

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
	"github.com/wendylabsinc/wendy/go/internal/agent/udpmessage"
	"go.uber.org/zap"
)

// Cloud transports terminate in memory. Each stream needs a live application
// port or its own admitted delivery session. There is no management port here.
func startCloudApplicationEndpoint(ctx context.Context, credentials *localmesh.Credentials, ingress meshsession.Authorizer, admitDelivery meshsession.DeliveryAdmission, messages *udpmessage.Manager, logger *zap.Logger, launch func(func())) (*meshsession.ApplicationListener, func()) {
	server, err := meshsession.NewServer(credentials, ingress, messages)
	if err != nil {
		logger.Error("Cloud application admission unavailable", zap.Error(err))
		return nil, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	listener := meshsession.NewApplicationListener()
	launch(func() {
		defer server.Close()
		if err := server.ServeCloudDeliveryTLS(ctx, listener, admitDelivery); err != nil && ctx.Err() == nil {
			logger.Error("Cloud application admission stopped", zap.Error(err))
		}
	})
	return listener, func() {
		cancel()
		_ = listener.Close()
		_ = server.Close()
	}
}
