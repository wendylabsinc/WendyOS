package enrollflow

import (
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// ExpectedIdentityForPin turns a stored pin into the identity a handshake must
// match, or nil when the pin names no device.
//
// A recorded tenant SPIFFE principal is preferred over the (org, asset) pair:
// certs.WendyIdentity.SameEntity compares principals when both sides carry one,
// and a pki-core-issued leaf carries no org at all, so comparing the pair alone
// would compare an id against a blank org and refuse the very device the pin
// was written from.
func ExpectedIdentityForPin(pin config.DevicePin) *certs.WendyIdentity {
	if pin.Principal != "" {
		if id, err := certs.ParsePrincipal(pin.Principal); err == nil {
			return &id
		}
	}
	if pin.AssetID == "" {
		return nil
	}
	return &certs.WendyIdentity{OrgID: int32(pin.OrgID), EntityType: certs.EntityAsset, EntityID: pin.AssetID}
}

// BindVerified updates all requested names in the supplied snapshot only
// after every prior binding has been checked. Call only after Reconnect
// verifies the enrolled device. The caller owns the storage transaction.
func BindVerified(cfg *config.Config, cloud string, identity certs.WendyIdentity, keys ...string) (bool, error) {
	if cfg == nil || identity.EntityType != certs.EntityAsset || identity.EntityID == "" || !identity.Scope().Known() {
		return false, certs.ErrExpectedDeviceIdentity
	}
	for _, key := range keys {
		if key == "" {
			continue
		}
		if pin, ok := cfg.DevicePinFor(key); ok {
			expected := ExpectedIdentityForPin(pin)
			if expected != nil && !expected.SameEntity(identity) {
				return false, fmt.Errorf("saved binding for %q belongs to another device; clear that binding explicitly before replacing it", key)
			}
		}
	}
	changed := false
	for _, key := range keys {
		if key == "" {
			continue
		}
		if pin, ok := cfg.DevicePinFor(key); ok {
			if expected := ExpectedIdentityForPin(pin); expected != nil && expected.SameEntity(identity) {
				continue
			}
		}
		cfg.SetDevicePin(key, int(identity.OrgID), cloud, identity.EntityID, identity.Principal)
		changed = true
	}
	return changed, nil
}
