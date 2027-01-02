package commands

import (
	"context"
	"errors"
	"fmt"
	"github.com/wendylabsinc/wendy/go/internal/shared/savedaccount"
	"strconv"

	"github.com/wendylabsinc/wendy/go/enrollment"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollflow"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

type DesktopEnrollment = enrollment.Status

type DesktopEnrollmentOrganization struct {
	Account, ID, Name, Email string
}

func DesktopDeviceEnrollment(ctx context.Context, conn *grpcclient.AgentConnection) (*DesktopEnrollment, error) {
	if conn == nil {
		return nil, errors.New("device provisioning service is unavailable")
	}
	return enrollment.Read(ctx, conn.Conn, deviceOrganizationName)
}

// Each option is a saved organization-scoped identity, not the global default.
func DesktopEnrollmentOrganizations(ctx context.Context) ([]DesktopEnrollmentOrganization, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	result := []DesktopEnrollmentOrganization{}
	for _, auth := range cfg.Auth {
		if len(auth.Certificates) == 0 {
			continue
		}
		id := auth.OrganizationKey()
		if id == "" || id == "0" {
			continue
		}
		name := cloudOrganizationName(ctx, &auth)
		if name == "" {
			name = id
		}
		result = append(result, DesktopEnrollmentOrganization{Account: auth.Name, ID: id, Name: name, Email: savedaccount.Describe(auth).Email})
	}
	return result, nil
}

// DesktopEnrollDevice returns the verified connection for subsequent device operations.
// The caller must replace and close the original connection when it differs.
func DesktopEnrollDevice(ctx context.Context, conn *grpcclient.AgentConnection, account, organization, name string) (*grpcclient.AgentConnection, error) {
	if account == "" || organization == "" {
		return nil, errors.New("choose an organization before enrolling")
	}
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	auth, ok := cfg.ContextByName(account)
	if !ok || len(auth.Certificates) == 0 || auth.OrganizationKey() != organization {
		return nil, failure.Wrap(errors.New("this organization account is no longer available; sign in and choose it again"), failure.AuthenticationRequired, failure.SignIn)
	}
	if err := ensureFreshCertificateFn(ctx, auth); err != nil {
		return nil, fmt.Errorf("sign in to this organization again: %w", err)
	}
	if err := validateEnrollmentCertificate(auth); err != nil {
		return nil, err
	}
	current, err := DesktopDeviceEnrollment(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("check device enrollment before trying again: %w", err)
	}
	if current.Enrolled {
		return nil, errors.New("this device is already enrolled")
	}
	identity, name, err := runEnrollDeviceIdentity(ctx, conn, auth, name, 0)
	if err != nil {
		return nil, err
	}
	return verifyAndSaveEnrollment(ctx, conn, auth, identity, name)
}

type enrollmentBindingRecorderKey struct{}

// verifyAndSaveEnrollment shares the exact-identity reconnect and persistence
// between CLI enrollment and desktop enrollment. Reset recovery defers the
// save until its old binding has been cleared, but never defers verification.
func verifyAndSaveEnrollment(ctx context.Context, prior *grpcclient.AgentConnection, auth *config.AuthConfig, identity *certs.WendyIdentity, name string) (*grpcclient.AgentConnection, error) {
	if prior == nil || auth == nil || identity == nil || identity.EntityType != certs.EntityAsset || identity.EntityID == "" || !identity.Scope().Known() {
		return nil, certs.ErrExpectedDeviceIdentity
	}
	organization := identity.TenantUUID
	if organization == "" {
		organization = strconv.FormatInt(int64(identity.OrgID), 10)
	}
	verified, err := enrollflow.Reconnect(ctx, prior, auth, identity, organization, openPinStore)
	if err != nil {
		return nil, fmt.Errorf("enrollment was sent, but could not be verified; reconnect and check its status: %w", err)
	}
	save := func() error { return saveEnrollmentBinding(prior, auth, identity, name) }
	if record, ok := ctx.Value(enrollmentBindingRecorderKey{}).(func(func() error)); ok {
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
func saveEnrollmentBinding(prior *grpcclient.AgentConnection, auth *config.AuthConfig, identity *certs.WendyIdentity, name string) error {
	if prior == nil || auth == nil || identity == nil || identity.EntityType != certs.EntityAsset || identity.EntityID == "" || !identity.Scope().Known() {
		return certs.ErrExpectedDeviceIdentity
	}
	selectedKey := prior.DevicePinKey
	if selectedKey == "" {
		selectedKey = prior.Host
		if selectedKey == "" && prior.Addr != "" {
			selectedKey = pinKeyForAddr(prior.Addr)
		}
	}
	keys := []string{name, selectedKey}
	err := config.Update(func(cfg *config.Config) (bool, error) {
		return enrollflow.BindVerified(cfg, auth.CloudGRPC, *identity, keys...)
	})
	if err != nil {
		return err
	}
	// Retire only names now covered by the verified cloud binding, and only
	// if their saved key matches the device that performed enrollment.
	if spki := prior.LocalDeviceKey(); len(spki) > 0 {
		pins, err := openLocalPinStoreFn()
		if err != nil {
			return err
		}
		return pins.ForgetLocal(spki, keys...)
	}
	return nil
}
