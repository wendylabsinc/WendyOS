package commands

import (
	"context"
	"strconv"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

type deviceOrganizationInfo struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

func (o *deviceOrganizationInfo) label() string {
	if o.ID == "" {
		return "Not enrolled"
	}
	if o.Name != "" {
		return o.Name + " (" + o.ID + ")"
	}
	return o.ID
}

// A nil result means enrollment is unknown; an empty ID means the agent
// explicitly reported that it is not enrolled. Neither lookup may fail info.
func deviceOrganization(ctx context.Context, conn *grpcclient.AgentConnection) *deviceOrganizationInfo {
	if conn == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, agentdial.OrgNameResolveTimeout)
	defer cancel()

	resp, err := agentdial.DeviceProvisioning(ctx, conn)
	if err != nil {
		return nil
	}
	if resp.GetNotProvisioned() != nil {
		return &deviceOrganizationInfo{}
	}
	prov := resp.GetProvisioned()
	if prov == nil {
		return nil
	}

	org := &deviceOrganizationInfo{}
	if principal := prov.GetPrincipalUri(); principal != "" {
		identity, err := certs.ParsePrincipal(principal)
		if err != nil {
			return nil
		}
		org.ID = identity.TenantUUID
	} else if prov.GetOrganizationId() > 0 {
		org.ID = strconv.FormatInt(int64(prov.GetOrganizationId()), 10)
	}
	if org.ID == "" {
		return nil
	}
	org.Name = deviceOrganizationName(ctx, prov.GetCloudHost(), org.ID)
	return org
}

func deviceOrganizationName(ctx context.Context, endpoint, organization string) string {
	return organizationDirectory().DeviceOrganizationName(ctx, endpoint, organization)
}
