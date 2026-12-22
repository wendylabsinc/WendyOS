package commands

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicepin"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"

	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

// connectUnboundSetupTarget is used by enrollment and Wi-Fi setup before the
// ordinary management dial. It never overrides a saved identity, including an
// older incomplete pin, or treats an enrolled or unknown state as a setup endpoint.
//
// Enrollment reports every failure here (handled=true), except a Closed device:
// it is left to the ordinary resolver, which dials it over the local key.
// Wi-Fi setup reports handled=false unless it produced a connection, so the ordinary resolver keeps
// its typed refusals, Cloud name fallback, recovery and Bluetooth fallback, and
// a CLI without certificates keeps its existing plaintext behavior.
func connectUnboundSetupTarget(ctx context.Context, pinKey, addr string, extraCandidates ...string) (*SelectedDevice, bool, error) {
	wifi := unboundSetupScopeFrom(ctx) == unboundSetupWiFi
	cfg, err := config.Load()
	if err != nil {
		return nil, true, err
	}
	if _, _, pinned := agentdial.LookupPin(cfg, pinKey); pinned {
		return nil, false, nil
	}
	// A device key pinned locally (Closed when last reached) is a saved
	// identity too; the ladder refuses to reach it in the clear.
	if pinKey != "" {
		store, err := cliDial.OpenLocalPinStore()
		if err != nil {
			return nil, true, agentdial.RefuseIdentity("cannot check the device key for %q: %v", pinKey, err)
		}
		if store.Has(devicepin.LocalPinKey(pinKey)) {
			return nil, false, nil
		}
	}
	if wifi && !hasStoredCLICerts(cfg) {
		// The ordinary ladder already dials plaintext without certificates.
		return nil, false, nil
	}
	conn, err := connectEnrollmentPlaintext(ctx, append(cliDial.ResolveAddrCandidates(ctx, addr), extraCandidates...))
	if err != nil {
		// A Closed device refuses a caller without a key (PermissionDenied).
		if (wifi && ctx.Err() == nil) || (!wifi && status.Code(err) == codes.PermissionDenied) {
			return nil, false, nil
		}
		return nil, true, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, agentdial.AgentPlaintextProbeTimeout)
	defer cancel()
	state, err := agentdial.DeviceProvisioning(probeCtx, conn)
	if err != nil || state.GetNotProvisioned() == nil {
		conn.Close()
		if wifi && ctx.Err() == nil {
			return nil, false, nil
		}
		if err == nil {
			err = fmt.Errorf("explicit setup requires an unprovisioned device; enrolled-device management requires a trusted expected identity")
		}
		return nil, true, err
	}
	// A Closed device with keyless apps can answer the plaintext probe.
	// Management commands must use the ordinary authenticated resolver.
	access, err := agentpbv2.NewWendyAccessServiceClient(conn.Conn).GetAccess(probeCtx, &agentpbv2.GetAccessRequest{})
	if err != nil && status.Code(err) != codes.Unimplemented {
		conn.Close()
		if wifi && ctx.Err() == nil {
			return nil, false, nil
		}
		return nil, true, err
	}
	if err == nil && access.GetShape() != agentpbv2.AccessShape_ACCESS_SHAPE_OPEN {
		conn.Close()
		return nil, false, nil
	}
	conn.DevicePinKey = pinKey
	return &SelectedDevice{Agent: conn, unverifiedSetup: true}, true, nil
}

// hasStoredCLICerts mirrors loadStoredCLICerts for an already loaded config.
func hasStoredCLICerts(cfg *config.Config) bool {
	for _, auth := range cfg.Auth {
		if len(auth.Certificates) > 0 {
			return true
		}
	}
	return false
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
	conn, err := connectEnrollmentPlaintext(ctx, failure.Candidates)
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to trusted device %q for enrollment: %w", failure.PinKey, err)
	}
	// This connection is authorized only for the enrollment callback. Giving
	// it a PinKey would reapply the old identity before enrollment can replace it.
	conn.DevicePinKey = failure.PinKey
	return &SelectedDevice{Agent: conn}, trust, nil
}

func connectEnrollmentPlaintext(ctx context.Context, candidates []string) (*grpcclient.AgentConnection, error) {
	var failures []error
	for _, addr := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conn, err := cliDial.ConnectPlaintext(ctx, addr)
		if err == nil {
			// Connect is lazy. Require a live agent before sending enrollment
			// material, and give each candidate a bounded probe.
			probeCtx, cancel := context.WithTimeout(ctx, agentdial.AgentPlaintextProbeTimeout)
			version, probeErr := conn.AgentService.GetAgentVersion(probeCtx, &agentpb.GetAgentVersionRequest{})
			cancel()
			if probeErr == nil {
				conn.CacheAgentVersion(version)
				return conn, nil
			}
			conn.Close()
			err = probeErr
		}
		failures = append(failures, fmt.Errorf("%s: %w", addr, err))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, errors.Join(failures...)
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
