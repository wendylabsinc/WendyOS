package commands

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// validateServicesBeforeReplace asks the agent to check every service's create
// request before any service is replaced. A multi-service deploy creates its
// services one by one, so without the check a service the agent refuses
// leaves the services before it on the new version and the rest on the old
// one (WDY-3850). It reports every refusal at once. An agent that predates
// ValidateContainer answers Unimplemented, and the deploy goes on service by
// service as before. The first service is created first, so it names the
// container that shared-namespace services of this deployment will join.
func validateServicesBeforeReplace(ctx context.Context, svc agentpb.WendyContainerServiceClient, names []string, request func(name string) (*agentpb.CreateContainerRequest, error)) error {
	var refusals []error
	for i, name := range names {
		req, err := request(name)
		if err != nil {
			return err
		}
		if i == 0 {
			ctx = metadata.AppendToOutgoingContext(ctx, appconfig.NamespaceOwnerMetadataKey, req.GetAppName())
		}
		if _, err := svc.ValidateContainer(ctx, req); err != nil {
			if status.Code(err) == codes.Unimplemented {
				return nil
			}
			refusals = append(refusals, fmt.Errorf("service %s: %s", name, status.Convert(err).Message()))
		}
	}
	if len(refusals) > 0 {
		return fmt.Errorf("the device would refuse these services, so none of the %d services was replaced:\n%w", len(names), errors.Join(refusals...))
	}
	return nil
}
