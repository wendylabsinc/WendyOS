package main

import (
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/agent/mesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
)

func dialApplicationUDPWithCloudFallback(local, cloud func() (mesh.UDPFlow, error)) (mesh.UDPFlow, error) {
	flow, err := local()
	// Cloud applies its own receiving-port policy to the same app endpoint.
	if errors.Is(err, meshsession.ErrNoRoute) || errors.Is(err, meshsession.ErrDenied) {
		cloudFlow, cloudErr := cloud()
		if errors.Is(err, meshsession.ErrDenied) && errors.Is(cloudErr, meshsession.ErrNoRoute) {
			return nil, err
		}
		return cloudFlow, cloudErr
	}
	return flow, err
}
