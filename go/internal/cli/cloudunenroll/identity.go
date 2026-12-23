package cloudunenroll

import (
	"fmt"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"strings"
)

// Cloud asset IDs identify inventory rows. Only the enrollment binding names
// the certificate principal. Never learn this binding from the peer itself.
func DeviceIdentity(asset *cloudpbv2.Asset, id, tenant string) (*certs.WendyIdentity, error) {
	if asset.GetId() != id || asset.GetOrganizationId() != tenant {
		return nil, fmt.Errorf("Cloud returned a device belonging to a different asset or tenant")
	}
	name := DeviceID(asset)
	if name == "" {
		return nil, fmt.Errorf("Cloud has no certificate identity recorded for this device")
	}
	for _, segment := range strings.Split(name, "/") {
		if len(segment) == 0 || len(segment) > 64 || segment == "." || segment == ".." {
			return nil, fmt.Errorf("Cloud returned an invalid device certificate identity")
		}
		for _, c := range segment {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
				return nil, fmt.Errorf("Cloud returned an invalid device certificate identity")
			}
		}
	}
	identity, err := certs.ParsePrincipal("spiffe://wendy.sh/tenant/" + tenant + "/device/" + name)
	if err != nil {
		return nil, err
	}
	return &identity, nil
}
