package accountops

import (
	"context"
	"fmt"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/savedaccount"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"io"
	"time"
)

// Directory resolves account labels without renewing the login used by the caller.
type Directory struct {
	Refresh cloudsession.RefreshAccessToken
	Fresh   func(*config.AuthConfig, time.Duration) bool
	Legacy  func(context.Context, *config.AuthConfig) ([]*cloudpb.Organization, error)
}

// OrgPageSize is the explicit page size sent to ListOrganizations. The server
// applies a small default (20) when the request omits a limit, which silently
// truncated the org picker to the 20 oldest orgs (WDY: orgs past the first page
// were unreachable — see listOrgsFromCloudImpl).
const OrgPageSize = 200

// OrgPageCap bounds the pagination loop so a server that keeps returning full
// pages cannot spin forever.
const OrgPageCap = 50

func (svc Services) LegacyOrganizations(ctx context.Context, auth *config.AuthConfig) ([]*cloudpb.Organization, error) {
	conn, err := cloudsession.Dial(auth, svc.Refresh)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	client := cloudpb.NewOrganizationServiceClient(conn)

	// The RPC is paginated: it streams one page per call and honours
	// offset/limit. Keep requesting pages until one comes back short (or empty),
	// otherwise only the first page of orgs ever reaches the picker.
	var orgs []*cloudpb.Organization
	offset := int32(0)
	limit := int32(OrgPageSize)
	for page := 0; page < OrgPageCap; page++ {
		req := &cloudpb.ListOrganizationsRequest{Offset: &offset, Limit: &limit}
		cloudCtx, err := cloudsession.Context(ctx, auth, svc.Refresh)
		if err != nil {
			return nil, err
		}
		stream, err := client.ListOrganizations(cloudCtx, req)
		if err != nil {
			return nil, fmt.Errorf("listing organizations: %w", err)
		}

		received := int32(0)
		for {
			resp, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("receiving organizations: %w", err)
			}
			if org := resp.GetOrganization(); org != nil {
				received++
				orgs = append(orgs, org)
			}
		}
		if received < limit {
			break
		}
		offset += received
	}
	return orgs, nil
}

const cloudOrganizationNameTTL = time.Hour

func (d Directory) Name(ctx context.Context, auth *config.AuthConfig) string {
	if auth != nil {
		if fresh := config.FreshOrganizationName(auth.CloudGRPC, auth.OrganizationKey(), cloudOrganizationNameTTL); fresh != "" {
			return fresh
		}
	}
	cached := ""
	if auth != nil && len(auth.Certificates) > 0 {
		cached = config.OrganizationName(auth.CloudGRPC, auth.OrganizationKey())
	}
	if auth == nil {
		return cached
	}
	// A background display lookup must not rotate refresh tokens or mutate
	// the session being used by the picker/device scan. Use the current token;
	// one that would need a refresh leaves the last known name in place. The
	// issuer stays: it is what keeps a cnf-bound token on DPoP rather than a
	// Bearer that Cloud rejects (WDY-3524). The margin outlasts the timeout
	// below, so the in-call freshness check never triggers a refresh.
	if auth.OAuthIssuer != "" && (d.Fresh == nil || !d.Fresh(auth, 2*time.Minute)) {
		return cached
	}
	lookupAuth := *auth
	lookupAuth.Certificates = append([]config.CertificateInfo(nil), auth.Certificates...)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	name := d.fetchName(ctx, &lookupAuth)
	if name == "" {
		return cached
	}
	config.SetOrganizationName(auth.CloudGRPC, auth.OrganizationKey(), name)
	return name
}

func (d Directory) fetchName(ctx context.Context, auth *config.AuthConfig) string {
	if auth == nil || len(auth.Certificates) == 0 {
		return ""
	}
	if tenant := auth.Certificates[0].TenantUUID(); tenant != "" {
		conn, err := cloudsession.Dial(auth, d.Refresh)
		if err != nil {
			return ""
		}
		defer conn.Close()
		cloudCtx, err := cloudsession.Context(ctx, auth, d.Refresh)
		if err != nil {
			return ""
		}
		org, err := pb.NewOrganizationServiceClient(conn).GetOrganization(cloudCtx, &pb.GetOrganizationRequest{Id: tenant})
		if err != nil || org.GetId() != tenant {
			return ""
		}
		return org.GetName()
	}
	orgs, err := d.Legacy(ctx, auth)
	if err != nil {
		return ""
	}
	for _, o := range orgs {
		if o.GetId() == int32(auth.Certificates[0].OrganizationID) {
			return o.GetName()
		}
	}
	return ""
}

func (d Directory) DeviceOrganizationName(ctx context.Context, endpoint, organization string) string {
	cached := config.OrganizationName(endpoint, organization)
	cfg, err := config.Load()
	if err != nil {
		return cached
	}
	for _, auth := range cfg.Auth {
		if auth.CloudGRPC != endpoint {
			continue
		}
		for _, cert := range auth.Certificates {
			lookup := auth
			lookup.Certificates = []config.CertificateInfo{cert}
			if lookup.OrganizationKey() == organization {
				return d.Name(ctx, &lookup)
			}
		}
	}
	return cached
}

type EnrollmentOrganization struct {
	Account, ID, Name, Email string
}

// Each option is a saved organization-scoped identity, not the global default.
func (d Directory) EnrollmentOrganizations(ctx context.Context) ([]EnrollmentOrganization, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	result := []EnrollmentOrganization{}
	for _, auth := range cfg.Auth {
		if len(auth.Certificates) == 0 {
			continue
		}
		id := auth.OrganizationKey()
		if id == "" || id == "0" {
			continue
		}
		name := d.Name(ctx, &auth)
		if name == "" {
			name = id
		}
		result = append(result, EnrollmentOrganization{Account: auth.Name, ID: id, Name: name, Email: savedaccount.Describe(auth).Email})
	}
	return result, nil
}
