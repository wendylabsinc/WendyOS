package enrollflow

import (
	"context"
	"fmt"
	"strconv"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func Legacy(ctx context.Context, conn *grpcclient.AgentConnection, auth *config.AuthConfig, name string, orgOverride int32, refresh cloudsession.RefreshAccessToken, progress func()) (*certs.WendyIdentity, string, error) {
	cert := auth.Certificates[0]

	cloudConn, err := cloudsession.Dial(auth, refresh)
	if err != nil {
		return nil, "", err
	}
	defer cloudConn.Close()

	tokenCtx, err := cloudsession.Context(ctx, auth, refresh)
	if err != nil {
		return nil, "", err
	}

	// The selected session already identifies the enrollment organization.
	// Avoid requiring the organization-listing API just to enroll a device.
	orgID := int32(cert.OrganizationID)
	if orgOverride != 0 {
		orgID = orgOverride
	}

	certClient := cloudpb.NewCertificateServiceClient(cloudConn)
	tokenResp, err := certClient.CreateAssetEnrollmentToken(tokenCtx, &cloudpb.CreateAssetEnrollmentTokenRequest{
		OrganizationId: orgID,
		Name:           name,
		TtlSeconds:     600,
	})
	if status.Code(err) == codes.Unimplemented {
		return nil, "", fmt.Errorf("this Cloud deployment does not support legacy device enrollment; sign in with 'wendy auth login --email <your-email>' and retry: %w", err)
	}
	if err != nil {
		return nil, "", fmt.Errorf("creating enrollment token: %w", err)
	}

	if progress != nil {
		progress()
	}
	_, err = conn.ProvisioningService.StartProvisioning(ctx, &agentpb.StartProvisioningRequest{
		OrganizationId:  tokenResp.GetOrganizationId(),
		AssetId:         tokenResp.GetAssetId(),
		EnrollmentToken: tokenResp.GetEnrollmentToken(),
		CloudHost:       auth.CloudGRPC,
	})
	if err != nil {
		return nil, "", fmt.Errorf("enrolling device: %w", err)
	}

	return &certs.WendyIdentity{OrgID: tokenResp.GetOrganizationId(), EntityType: certs.EntityAsset, EntityID: strconv.FormatInt(int64(tokenResp.GetAssetId()), 10)}, name, nil
}
