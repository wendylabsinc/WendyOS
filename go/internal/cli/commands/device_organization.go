package commands

import (
	"context"
	"errors"
	"strconv"

	"github.com/wendylabsinc/wendy/go/enrollment"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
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
	ctx, cancel := context.WithTimeout(ctx, orgNameResolveTimeout)
	defer cancel()

	resp, err := deviceProvisioning(ctx, conn)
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

func deviceProvisioning(ctx context.Context, conn *grpcclient.AgentConnection) (*agentpbv2.IsProvisionedResponse, error) {
	if conn == nil {
		return nil, errors.New("device provisioning service is unavailable")
	}
	return enrollment.Provisioning(ctx, conn.Conn)
}

func deviceOrganizationName(ctx context.Context, endpoint, organization string) string {
	cached := cachedOrganizationName(endpoint, organization)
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
				return cloudOrganizationName(ctx, &lookup)
			}
		}
	}
	return cached
}
