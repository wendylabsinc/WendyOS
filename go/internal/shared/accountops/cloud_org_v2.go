package accountops

import (
	"context"
	"fmt"
	"io"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

const orgPageSize = 200
const orgPageCap = 50

func (svc Services) Organizations(ctx context.Context, auth *config.AuthConfig) ([]*pb.Organization, error) {
	conn, err := cloudsession.Dial(auth, svc.Refresh)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	client := pb.NewOrganizationServiceClient(conn)
	var orgs []*pb.Organization
	for page := 0; page < orgPageCap; page++ {
		cloudCtx, err := cloudsession.Context(ctx, auth, svc.Refresh)
		if err != nil {
			return nil, err
		}
		stream, err := client.ListOrganizations(cloudCtx, &pb.ListOrganizationsRequest{Offset: new(int32(page * orgPageSize)), Limit: new(int32(orgPageSize))})
		if err != nil {
			return nil, err
		}
		received := 0
		for {
			r, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("listing organizations: %w", err)
			}
			if r.Organization != nil {
				orgs = append(orgs, r.Organization)
				config.SetOrganizationName(auth.CloudGRPC, r.Organization.Id, r.Organization.Name)
				received++
			}
		}
		if received < orgPageSize {
			return orgs, nil
		}
	}
	return nil, fmt.Errorf("Cloud returned too many organization pages")
}
