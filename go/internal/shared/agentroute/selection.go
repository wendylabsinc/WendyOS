package agentroute

import (
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudunenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// Selection is a resolved device route. Agent is an open, caller-owned
// connection. Lite describes a board whose transport opens on first use.
// Exactly one of Agent or Lite is set on a successful selection.
type Selection struct {
	Agent    *grpcclient.AgentConnection
	Lite     *models.ExternalDevice
	Selector string
	PinKey   string
}

// Close releases an open agent connection. Lite descriptions own no resources.
func (s *Selection) Close() {
	if s != nil && s.Agent != nil {
		s.Agent.Close()
	}
}

// CloudLite describes the Cloud relay for a Lite board. It preserves the
// enrolled device identity separately from the Cloud routing asset ID.
func CloudLite(auth *config.AuthConfig, asset *cloudpbv2.Asset, selector string) (*Selection, error) {
	if auth == nil || auth.CloudGRPC == "" || len(auth.Certificates) == 0 || auth.Certificates[0].TenantUUID() == "" || asset.GetId() == "" {
		return nil, fmt.Errorf("a Wendy Lite cloud device requires a cloud endpoint, tenant and asset UUID")
	}
	return &Selection{
		Lite: &models.ExternalDevice{
			ID:          "wendy-lite:cloud:" + asset.GetId(),
			DisplayName: asset.GetName(),
			ProviderKey: "wendy-lite",
			ConnectionInfo: map[string]string{
				"type":     "Cloud",
				"assetId":  asset.GetId(),
				"cloud":    auth.CloudGRPC,
				"tenantId": auth.Certificates[0].TenantUUID(),
				"deviceId": cloudunenroll.DeviceID(asset),
			},
			IsWendyDevice:   true,
			OS:              asset.GetOsType(),
			OSVersion:       asset.GetOsVersion(),
			CPUArchitecture: asset.GetArchitecture(),
		},

		Selector: selector,
	}, nil
}
