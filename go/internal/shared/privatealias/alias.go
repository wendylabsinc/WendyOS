// Package privatealias parses enrolled-device names and checks tenant scope.
package privatealias

import (
	"fmt"
	"net"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshname"
)

const ScopePrefix = "private-alias/"

type Alias struct {
	Host   string
	Label  string
	UUID   string
	Tenant meshid.Tenant
}

func (a Alias) PinKey(tenant meshid.Tenant) string {
	return ScopePrefix + tenant.String() + "/" + a.Host
}

// Private device aliases select an enrolled identity, rather than asking the
// operating system to resolve the private suffix. In particular, no desktop VPN
// is necessary for CLI selection. The previous private namespace keeps its
// existing resolution behavior.
func Parse(value string) (Alias, bool, error) {
	if scoped, found := strings.CutPrefix(value, ScopePrefix); found {
		tenantText, host, hasHost := strings.Cut(scoped, "/")
		tenant, err := meshid.ParseTenant(tenantText)
		if !hasHost || strings.Contains(host, "/") || err != nil {
			return Alias{}, true, fmt.Errorf("invalid scoped private device alias %q", value)
		}
		alias, matched, err := Parse(host)
		if err != nil {
			return Alias{}, true, err
		}
		if !matched {
			return Alias{}, true, fmt.Errorf("invalid scoped private device alias %q", value)
		}
		alias.Tenant = tenant
		return alias, true, nil
	}
	host := strings.ToLower(strings.TrimSuffix(value, "."))
	if bare, _, err := net.SplitHostPort(value); err == nil {
		parsed, matched, parseErr := Parse(bare)
		if matched {
			if parseErr != nil {
				return parsed, true, parseErr
			}
			return parsed, true, fmt.Errorf("private device alias %q selects an enrolled agent; omit the explicit port", value)
		}
	}
	if strings.HasSuffix(host, "."+meshname.Suffix) {
		return Alias{}, false, nil
	}
	if !strings.HasSuffix(host, "."+meshname.ShortSuffix) && host != meshname.ShortSuffix {
		return Alias{}, false, nil
	}
	alias := Alias{Host: host, Label: strings.TrimSuffix(host, "."+meshname.ShortSuffix)}
	for _, c := range value {
		if c > 127 {
			return alias, true, fmt.Errorf("invalid private device alias %q: ASCII DNS labels are required", value)
		}
	}
	if strings.HasPrefix(alias.Label, "device-") {
		if id, err := meshid.ParseDeviceUUID(strings.TrimPrefix(alias.Label, "device-")); err == nil {
			alias.UUID = id.String()
			return alias, true, nil
		}
	}
	label, ok := meshname.FriendlyLabel(alias.Label)
	if !ok || host == meshname.ShortSuffix {
		return alias, true, fmt.Errorf("invalid private device alias %q", value)
	}
	alias.Label = label
	return alias, true, nil
}

func (a Alias) AuthScope(cfg *config.Config, refuseIdentity func(string, ...any) error) (*config.AuthConfig, meshid.Tenant, error) {
	auth, err := config.ResolveAuth(cfg, "", nil)
	if err != nil {
		return nil, meshid.Tenant{}, err
	}
	if len(auth.Certificates) == 0 {
		return nil, meshid.Tenant{}, certs.ErrExpectedDeviceIdentity
	}
	tenant, err := meshid.ParseTenant(auth.Certificates[0].TenantUUID())
	if err != nil {
		return nil, meshid.Tenant{}, fmt.Errorf("private device aliases require a selected enrolled organization: %w", err)
	}
	if a.Tenant.IsValid() && a.Tenant != tenant {
		return nil, meshid.Tenant{}, refuseIdentity("private device alias %q was saved for organization %s; select that organization or choose a device explicitly", a.Host, a.Tenant)
	}
	return auth, tenant, nil
}
