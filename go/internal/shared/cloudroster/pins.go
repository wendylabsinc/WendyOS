package cloudroster

import (
	"strconv"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/pintarget"
)

// SeedPins caches the authenticated roster's bindings. A failure to persist
// these pins must not invalidate a successful inventory read. Callers decide
// whether and where to report the error.
func (r Roster) SeedPins(auth *config.AuthConfig) error {
	if auth == nil || len(auth.Certificates) == 0 {
		return nil
	}
	cert := auth.Certificates[0]
	pins := make(map[string]config.DevicePin)
	if cert.PrincipalURI == "" {
		// A legacy roster binds a name to a numeric asset. A missing ID would
		// pin the name to "0", which no device certificate can present.
		for _, a := range r.Legacy {
			if a.GetName() == "" || a.GetId() <= 0 {
				continue
			}
			pins[pintarget.NormalizeMDNSHost(a.GetName())] = config.DevicePin{
				OrgID: cert.OrganizationID, CloudGRPC: auth.CloudGRPC, AssetID: strconv.Itoa(int(a.GetId())), Source: config.PinSourceCloud,
			}
		}
	} else {
		tenant := cert.TenantUUID()
		if tenant == "" || auth.CloudGRPC == "" {
			return nil
		}
		// Ignore unbound assets and ambiguous normalized names. Binding a
		// shared name to either principal would refuse the other on the LAN.
		shared := make(map[string]bool)
		for _, asset := range r.V2 {
			if strings.TrimSpace(asset.GetName()) == "" || asset.GetId() == "" || asset.GetOrganizationId() != tenant {
				continue
			}
			key := pintarget.NormalizeMDNSHost(asset.GetName())
			if _, seen := pins[key]; seen {
				shared[key] = true
			}
			identity := Identity(auth, asset.GetId(), asset)
			pins[key] = config.DevicePin{
				OrgID: int(identity.OrgID), CloudGRPC: auth.CloudGRPC, AssetID: identity.EntityID,
				Principal: identity.Principal, Source: config.PinSourceCloud,
			}
		}
		for key := range shared {
			delete(pins, key)
		}
	}
	if len(pins) == 0 {
		return nil
	}
	// A steady-state refresh must not wait on another process's lock. For
	// both API versions, recheck changes under the lock so a refresh cannot
	// overwrite an unrelated profile update with a stale snapshot.
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if len(pinChanges(cfg, pins)) == 0 {
		return nil
	}
	return config.Update(func(cfg *config.Config) (bool, error) {
		changes := pinChanges(cfg, pins)
		for key, pin := range changes {
			cfg.SetDevicePinFrom(key, pin.OrgID, pin.CloudGRPC, pin.AssetID, pin.Principal, pin.Source)
		}
		return len(changes) > 0, nil
	})
}

// A UUID roster may supersede a legacy binding, but must never replace a
// different verified principal. Otherwise retrying a refused connection
// after a Cloud name change could reach the new holder of that name.
func pinChanges(cfg *config.Config, pins map[string]config.DevicePin) map[string]config.DevicePin {
	changes := make(map[string]config.DevicePin)
	for key, pin := range pins {
		existing, ok := cfg.DevicePinFor(key)
		if ok && (existing == pin || pin.Principal != "" && existing.Principal != "" && existing.Principal != pin.Principal) {
			continue
		}
		changes[key] = pin
	}
	return changes
}
