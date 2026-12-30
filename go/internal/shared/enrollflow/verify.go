package enrollflow

import (
	"context"
	"fmt"
	"strconv"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicepin"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

type Binding struct {
	Pins       func() certs.PinChecker
	Local      func() (*devicepin.Store, error)
	AddressKey func(string) string
	DeferSave  func(func() error)
}

// VerifyAndSave shares the exact-identity reconnect and persistence
// between CLI enrollment and desktop enrollment. Reset recovery defers the
// save until its old binding has been cleared, but never defers verification.
func (b Binding) VerifyAndSave(ctx context.Context, prior *grpcclient.AgentConnection, auth *config.AuthConfig, identity *certs.WendyIdentity, name string) (*grpcclient.AgentConnection, error) {
	if prior == nil || auth == nil || identity == nil || identity.EntityType != certs.EntityAsset || identity.EntityID == "" || !identity.Scope().Known() {
		return nil, certs.ErrExpectedDeviceIdentity
	}
	organization := identity.TenantUUID
	if organization == "" {
		organization = strconv.FormatInt(int64(identity.OrgID), 10)
	}
	verified, err := Reconnect(ctx, prior, auth, identity, organization, b.Pins)
	if err != nil {
		return nil, fmt.Errorf("enrollment was sent, but could not be verified; reconnect and check its status: %w", err)
	}
	save := func() error { return b.SaveBinding(prior, auth, identity, name) }
	if record := b.DeferSave; record != nil {
		record(save)
	} else if err := save(); err != nil {
		if verified != prior {
			verified.Close()
		}
		return nil, fmt.Errorf("enrollment was verified, but its local device binding could not be saved: %w", err)
	}
	return verified, nil
}

// Persist the identity minted by enrollment only after its exact-identity
// reconnect succeeds. This gives local PKI and BLE users a trusted expectation
// for later connections without learning a binding from an arbitrary peer.
func (b Binding) SaveBinding(prior *grpcclient.AgentConnection, auth *config.AuthConfig, identity *certs.WendyIdentity, name string) error {
	if prior == nil || auth == nil || identity == nil || identity.EntityType != certs.EntityAsset || identity.EntityID == "" || !identity.Scope().Known() {
		return certs.ErrExpectedDeviceIdentity
	}
	selectedKey := prior.DevicePinKey
	if selectedKey == "" {
		selectedKey = prior.Host
		if selectedKey == "" && prior.Addr != "" {
			selectedKey = b.AddressKey(prior.Addr)
		}
	}
	keys := []string{name, selectedKey}
	err := config.Update(func(cfg *config.Config) (bool, error) {
		return BindVerified(cfg, auth.CloudGRPC, *identity, keys...)
	})
	if err != nil {
		return err
	}
	// Retire only names now covered by the verified cloud binding, and only
	// if their saved key matches the device that performed enrollment.
	if spki := prior.LocalDeviceKey(); len(spki) > 0 {
		pins, err := b.Local()
		if err != nil {
			return err
		}
		return pins.ForgetLocal(spki, keys...)
	}
	return nil
}
