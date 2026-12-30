package cloudsession

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// A cloud selector names an asset in one organization and cloud, never a tunnel
// address or display name.
type Selector struct {
	Endpoint   string
	OrgID      int32
	AssetID    int32
	TenantUUID string
	AssetUUID  string
}

func (s Selector) String() string {
	if s.TenantUUID != "" {
		return (&url.URL{Scheme: "cloud", Host: s.Endpoint,
			Path: fmt.Sprintf("/tenant/%s/asset/%s", s.TenantUUID, s.AssetUUID)}).String()
	}
	return (&url.URL{Scheme: "cloud", Host: s.Endpoint,
		Path: fmt.Sprintf("/org/%d/asset/%d", s.OrgID, s.AssetID)}).String()
}

func ParseSelector(value string) (Selector, bool, error) {
	var selector Selector
	if !strings.HasPrefix(strings.ToLower(value), "cloud:") {
		return selector, false, nil
	}
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return selector, true, fmt.Errorf("invalid cloud device selector; expected cloud://host:port/org/ID/asset/ID")
	}
	parts := strings.Split(u.Path, "/")
	if len(parts) != 5 || parts[0] != "" || (parts[1] != "org" && parts[1] != "tenant") || parts[3] != "asset" {
		return selector, true, fmt.Errorf("invalid cloud device selector; expected /org/ID/asset/ID")
	}
	if parts[1] == "tenant" {
		tenant, tenantErr := uuid.Parse(parts[2])
		asset, assetErr := uuid.Parse(parts[4])
		if tenantErr != nil || assetErr != nil || tenant == uuid.Nil || asset == uuid.Nil {
			return selector, true, fmt.Errorf("cloud tenant and asset IDs must be nonzero UUIDs")
		}
		return Selector{Endpoint: u.Host, TenantUUID: tenant.String(), AssetUUID: asset.String()}, true, nil
	}
	org, orgErr := strconv.ParseInt(parts[2], 10, 32)
	asset, assetErr := strconv.ParseInt(parts[4], 10, 32)
	if orgErr != nil || assetErr != nil || org <= 0 || asset <= 0 {
		return selector, true, fmt.Errorf("cloud organization and asset IDs must be positive integers")
	}
	return Selector{Endpoint: u.Host, OrgID: int32(org), AssetID: int32(asset)}, true, nil
}

// InOrganization reports whether auth belongs to a saved device's
// organization. A tenant UUID identifies one organization on its own. A numeric
// organization ID is unique only within its Cloud endpoint, and only a legacy
// session carries one in that namespace. Cloud selectors and device pins both
// select sessions with it.
func InOrganization(auth *config.AuthConfig, endpoint string, orgID int32, tenant string) bool {
	if auth == nil || len(auth.Certificates) == 0 {
		return false
	}
	authTenant := auth.Certificates[0].TenantUUID()
	if tenant != "" {
		return authTenant == tenant
	}
	return orgID > 0 && authTenant == "" && auth.CloudGRPC == endpoint && int32(auth.Certificates[0].OrganizationID) == orgID
}

// A selector also names its endpoint, which Cloud recorded when it was saved.
func (s Selector) Matches(auth *config.AuthConfig) bool {
	return auth != nil && auth.CloudGRPC == s.Endpoint && InOrganization(auth, s.Endpoint, s.OrgID, s.TenantUUID)
}

// AssetKey retains UUIDs and formats legacy numeric identifiers.
func (s Selector) AssetKey() string {
	if s.AssetUUID != "" {
		return s.AssetUUID
	}
	return strconv.FormatInt(int64(s.AssetID), 10)
}

// Auth looks up the saved login for the exact Cloud endpoint and organization.
func (s Selector) Auth(cfg *config.Config) (*config.AuthConfig, error) {
	for i := range cfg.Auth {
		if s.Matches(&cfg.Auth[i]) {
			return &cfg.Auth[i], nil
		}
	}
	return nil, s.MissingAuth()
}

// MissingAuth reports that the scoped login is no longer available.
func (s Selector) MissingAuth() error {
	if s.TenantUUID != "" {
		return fmt.Errorf("no login for cloud %s tenant %s; log in to that tenant or choose another device", s.Endpoint, config.OrganizationLabel(s.Endpoint, s.TenantUUID))
	}
	return fmt.Errorf("no login for cloud %s organization %s; log in to that organization or choose another device", s.Endpoint, config.OrganizationLabel(s.Endpoint, fmt.Sprint(s.OrgID)))
}
