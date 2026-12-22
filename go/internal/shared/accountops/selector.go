package accountops

import (
	"fmt"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func AssetSelector(auth *config.AuthConfig, asset *pb.Asset) (string, error) {
	if auth == nil || auth.CloudGRPC == "" || len(auth.Certificates) == 0 || auth.Certificates[0].TenantUUID() == "" || asset.GetId() == "" {
		return "", fmt.Errorf("cloud selector requires a cloud endpoint, tenant and asset UUID")
	}
	key := (cloudsession.Selector{Endpoint: auth.CloudGRPC, TenantUUID: auth.Certificates[0].TenantUUID(), AssetUUID: asset.GetId()}).String()
	_, _, err := cloudsession.ParseSelector(key)
	return key, err
}

const LiteOS = "wendy-lite"

func IsLite(asset *pb.Asset) bool { return strings.EqualFold(asset.GetOsType(), LiteOS) }
