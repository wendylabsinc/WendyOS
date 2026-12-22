package agentdial

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/unpin"
)

// The identity checks themselves (device_pin.go, dial_target.go) always
// refuse a changed identity. Only a command's front door, with a person at a
// terminal, may ask whether to trust it (owner ruling 2026-11-13: "Treat it
// SSH style and ask for confirmation").

// ForgetSavedIdentity clears the saved identity for key, as `wendy device
// unpin` does, so the next connection is a first contact.
func ForgetSavedIdentity(key string) func() error {
	return func() error {
		return config.Update(func(cfg *config.Config) (bool, error) {
			unpin.DefaultResolver().ClearPinsGoverning(cfg, key)
			return true, nil
		})
	}
}

// SaveChangedIdentity replaces the saved identity for key with obs, clearing
// whatever the old one left behind (as `wendy device unpin` does).
func SaveChangedIdentity(key string, obs ObservedIdentity) func() error {
	return func() error {
		return config.Update(func(cfg *config.Config) (bool, error) {
			unpin.DefaultResolver().ClearPinsGoverning(cfg, key)
			cfg.SetDevicePin(key, obs.OrgID, CloudGRPCForIdentity(cfg, obs), obs.AssetID, obs.Principal)
			return true, nil
		})
	}
}
