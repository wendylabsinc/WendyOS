package agentdial

import (
	"context"
	"errors"

	"github.com/wendylabsinc/wendy/go/enrollment"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func DeviceProvisioning(ctx context.Context, conn *grpcclient.AgentConnection) (*agentpbv2.IsProvisionedResponse, error) {
	if conn == nil {
		return nil, errors.New("device provisioning service is unavailable")
	}
	return enrollment.Provisioning(ctx, conn.Conn)
}
