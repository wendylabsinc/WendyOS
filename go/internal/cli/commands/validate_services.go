package commands

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/projectservices"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func validateServicesBeforeReplace(ctx context.Context, svc agentpb.WendyContainerServiceClient, names []string, request func(name string) (*agentpb.CreateContainerRequest, error)) error {
	return projectservices.ValidateBeforeReplace(ctx, svc, names, request)
}
