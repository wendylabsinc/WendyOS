package commands

import (
	"context"
	"errors"
	"fmt"
	"os"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/deviceconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

var confirmEnrollmentTrustFn = func() (bool, error) {
	return tui.ConfirmDefaultNo("Do you want to trust this device anyways?", tea.WithOutput(os.Stderr))
}

// runWithEnrollmentTarget keeps a trust override inside enrollment. It never
// unpins an offline device or retries selection against a different device.
func runWithEnrollmentTarget(ctx context.Context, connect func() (*SelectedDevice, error), enroll func(*SelectedDevice) error) error {
	target, err := connect()
	var trust *enrollmentTrust
	if err != nil {
		target, trust, err = recoverEnrollmentTrust(ctx, err)
		if err != nil {
			return err
		}
	}
	defer target.Close()
	var saveBindings []func() error
	target.recordEnrollmentBinding = func(save func() error) { saveBindings = append(saveBindings, save) }
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := enroll(target); err != nil {
		return err
	}
	if trust != nil {
		if err := trust.clearPreviousIdentity(); err != nil {
			return err
		}
	}
	for _, save := range saveBindings {
		if err := save(); err != nil {
			return err
		}
	}
	return nil
}

type enrollmentTrust struct {
	pinKey    string
	pinnedKey string
	pin       config.DevicePin
}

type unboundSetupSelectionKey struct{}

type unboundSetupScope int

const (
	unboundSetupNone unboundSetupScope = iota
	unboundSetupEnrollment
	unboundSetupWiFi
)

// Only explicit enrollment and Wi-Fi setup may use an unbound setup endpoint.
// The scope follows picker selection and discovery probes, but does not enable
// enrollment trust recovery or permit overriding any saved device binding.
func withUnboundSetupSelection(ctx context.Context) context.Context {
	return context.WithValue(ctx, unboundSetupSelectionKey{}, unboundSetupEnrollment)
}

// withWiFiSetupSelection scopes the setup exception to Wi-Fi commands. Unlike
// enrollment, Wi-Fi setup only adds a connection the ordinary resolver would
// refuse; every other outcome is left to the ordinary resolver.
func withWiFiSetupSelection(ctx context.Context) context.Context {
	return context.WithValue(ctx, unboundSetupSelectionKey{}, unboundSetupWiFi)
}

func unboundSetupScopeFrom(ctx context.Context) unboundSetupScope {
	scope, _ := ctx.Value(unboundSetupSelectionKey{}).(unboundSetupScope)
	return scope
}

func isUnboundSetupSelection(ctx context.Context) bool {
	return unboundSetupScopeFrom(ctx) != unboundSetupNone
}

func connectUnboundSetupTarget(ctx context.Context, pinKey, addr string, extraCandidates ...string) (*SelectedDevice, bool, error) {
	purpose := deviceconnect.SetupEnrollment
	if unboundSetupScopeFrom(ctx) == unboundSetupWiFi {
		purpose = deviceconnect.SetupWiFi
	}
	conn, handled, err := deviceconnect.UnboundSetup(ctx, cliDial, purpose, pinKey, addr, extraCandidates...)
	if err != nil || !handled {
		return nil, handled, err
	}
	return &SelectedDevice{Agent: conn, unverifiedSetup: true}, true, nil
}

func recoverEnrollmentTrust(ctx context.Context, cause error) (*SelectedDevice, *enrollmentTrust, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var failure *agentdial.NoAuthenticatedEndpointError
	if jsonOutput || !isInteractiveTerminal() || !errors.As(cause, &failure) ||
		failure.CertSeen || failure.PinKey == "" || failure.PinnedKey == "" || len(failure.Candidates) == 0 {
		return nil, nil, cause
	}
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, fmt.Errorf("loading saved device identity: %w", err)
	}
	pin, key, ok := agentdial.LookupPin(cfg, failure.PinKey)
	if !ok || key != failure.PinnedKey {
		return nil, nil, fmt.Errorf("saved identity for %q changed; retry enrollment", failure.PinKey)
	}
	trust := &enrollmentTrust{pinKey: failure.PinKey, pinnedKey: key, pin: pin}
	fmt.Fprintf(os.Stderr, "Device %q did not answer with an authenticated identity.\n", failure.PinKey)
	fmt.Fprintln(os.Stderr, "Trusting it allows enrollment over an unauthenticated connection. Its previous saved identity will be cleared only after enrollment succeeds.")
	accepted, err := confirmEnrollmentTrustFn()
	if errors.Is(err, tui.ErrCancelled) {
		return nil, nil, ErrUserCancelled
	}
	if err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if !accepted {
		return nil, nil, cause
	}

	// The failed authenticated dial captured these addresses. Do not reopen
	// the picker or consult a newly selected default after consent.
	conn, err := deviceconnect.EnrollmentPlaintext(ctx, cliDial, failure.Candidates)
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to trusted device %q for enrollment: %w", failure.PinKey, err)
	}
	// This connection is authorized only for the enrollment callback. Giving
	// it a PinKey would reapply the old identity before enrollment can replace it.
	conn.DevicePinKey = failure.PinKey
	return &SelectedDevice{Agent: conn}, trust, nil
}

func (t *enrollmentTrust) clearPreviousIdentity() error {
	var cleared []clearedPin
	err := config.Update(func(cfg *config.Config) (bool, error) {
		pin, key, ok := agentdial.LookupPin(cfg, t.pinKey)
		if !ok || key != t.pinnedKey || pin != t.pin {
			return false, fmt.Errorf("saved identity for %q changed during enrollment", t.pinKey)
		}
		cleared = clearPinsGoverning(cfg, t.pinKey)
		return clearedAnyConfigPin(cleared), nil
	})
	if err != nil {
		return fmt.Errorf("device enrolled, but its previous saved identity could not be cleared: %w", err)
	}
	_ = sessionbroker.InvalidateAll()
	printClearedPins(os.Stderr, cleared)
	return nil
}
