// Package enrollment reads device identity over an existing agent connection.
// Optional organization name lookup belongs to the application.
package enrollment

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Provisioning asks the agent for its enrollment over the v2 service,
// which carries principal_uri, and falls back to v1 on an agent that predates
// it. A v1 answer is returned in the v2 shape with principal_uri unset.
func Provisioning(ctx context.Context, conn *grpc.ClientConn) (*agentpbv2.IsProvisionedResponse, error) {
	if conn == nil {
		return nil, errors.New("device provisioning service is unavailable")
	}
	resp, err := agentpbv2.NewWendyProvisioningServiceClient(conn).IsProvisioned(ctx, &agentpbv2.IsProvisionedRequest{})
	if status.Code(err) != codes.Unimplemented {
		return resp, err
	}
	legacy, err := agentpb.NewWendyProvisioningServiceClient(conn).IsProvisioned(ctx, &agentpb.IsProvisionedRequest{})
	if err != nil {
		return nil, err
	}
	if legacy.GetNotProvisioned() != nil {
		return &agentpbv2.IsProvisionedResponse{ResponseType: &agentpbv2.IsProvisionedResponse_NotProvisioned{
			NotProvisioned: &agentpbv2.NotProvisionedResponse{},
		}}, nil
	}
	if prov := legacy.GetProvisioned(); prov != nil {
		return &agentpbv2.IsProvisionedResponse{ResponseType: &agentpbv2.IsProvisionedResponse_Provisioned{
			Provisioned: &agentpbv2.ProvisionedResponse{CloudHost: prov.GetCloudHost(), OrganizationId: prov.GetOrganizationId(), AssetId: prov.GetAssetId()},
		}}, nil
	}
	return &agentpbv2.IsProvisionedResponse{}, nil
}

// A failed or incomplete status read must never become an unenrolled device.
type Status struct {
	Enrolled                         bool
	OrganizationID, OrganizationName string
	DeviceID                         string
}

// Read preserves the distinction between a confirmed unenrolled device and a
// failed or incomplete status read. Pass nil to omit organization lookup.
func Read(ctx context.Context, conn *grpc.ClientConn, organizationName func(context.Context, string, string) string) (*Status, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	response, err := Provisioning(ctx, conn)
	if err != nil {
		return nil, err
	}
	if response.GetNotProvisioned() != nil {
		return &Status{}, nil
	}
	if response.GetProvisioned() == nil {
		return nil, errors.New("the device did not report its enrollment status")
	}
	// Keep enrolled true even when an older agent omits its organization identity.
	result := &Status{Enrolled: true}
	provisioned := response.GetProvisioned()
	if principal := provisioned.GetPrincipalUri(); principal != "" {
		if identity, err := certs.ParsePrincipal(principal); err == nil {
			result.OrganizationID = identity.TenantUUID
			if identity.EntityType == certs.EntityAsset {
				result.DeviceID = identity.EntityID
			}
		}
	} else if provisioned.GetOrganizationId() > 0 {
		result.OrganizationID = strconv.FormatInt(int64(provisioned.GetOrganizationId()), 10)
	}
	if result.OrganizationID != "" && organizationName != nil {
		result.OrganizationName = organizationName(ctx, provisioned.GetCloudHost(), result.OrganizationID)
	}
	return result, nil
}
