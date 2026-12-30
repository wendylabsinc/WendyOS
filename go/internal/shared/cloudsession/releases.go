package cloudsession

import (
	"context"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
)

// ReleaseCatalog signs container release operations using its parent Cloud session.
type ReleaseCatalog struct {
	conn   grpc.ClientConnInterface
	auth   *config.AuthConfig
	tenant string
}

func NewReleaseCatalog(conn grpc.ClientConnInterface, auth *config.AuthConfig, tenant string) *ReleaseCatalog {
	return &ReleaseCatalog{conn: conn, auth: auth, tenant: tenant}
}

// Create creates release tag of appID; defaults is its default
// configuration (empty: none) and required the settings a deployment must
// give a value (wendy.json requiredEnv).
func (c *ReleaseCatalog) Create(ctx context.Context, appID, tag, defaults string, required []string) (string, error) {
	release := new(cloudpb.AppRelease)
	err := cloudrequest.Invoke(ctx, c.conn, c.auth, cloudpb.DeploymentService_CreateAppRelease_FullMethodName,
		&cloudpb.CreateAppReleaseRequest{AppId: appID, OrganizationId: c.tenant, Name: tag, ReleaseType: cloudpb.ReleaseType_CONTAINER, DefaultConfigJson: defaults, RequiredConfigNames: required}, release)
	if err != nil {
		return "", fmt.Errorf("creating release %s of %s: %w", tag, appID, err)
	}
	if release.GetId() == "" {
		return "", fmt.Errorf("creating release %s of %s: Cloud returned no release id", tag, appID)
	}
	return release.GetId(), nil
}

// SetDigest records the digest. UpdateAppRelease replaces the name
// too, so the tag is sent again.
func (c *ReleaseCatalog) SetDigest(ctx context.Context, id, tag, digest string) error {
	return cloudrequest.Invoke(ctx, c.conn, c.auth, cloudpb.DeploymentService_UpdateAppRelease_FullMethodName,
		&cloudpb.UpdateAppReleaseRequest{Id: id, Name: tag, ImageDigest: digest}, new(cloudpb.AppRelease))
}
