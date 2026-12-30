//go:build darwin || linux || windows

package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// preEnrollOptions carries the pre-enrollment flags from cobra into the
// install flow.
type preEnrollOptions struct {
	mode      preEnrollMode
	cloudGRPC string // --cloud-grpc: auth session to enroll with when several exist
	// ownerKeys (--close) is the access file the config partition carries:
	// the device starts Closed with this computer's local key as its owner.
	ownerKeys        []byte
	closedDeviceName string // name to verify after a private install
}

const (
	accessCloud   = "Cloud Enrolled"
	accessPrivate = "Privately Owned"
	accessOpen    = "Unsecured / Open"
)

func installAccessItems(privateSupported bool) []tui.PickerItem {
	items := []tui.PickerItem{{Name: accessCloud, Value: accessCloud, Description: "Your Wendy Cloud organization manages access."}}
	if privateSupported {
		items = append(items, tui.PickerItem{Name: accessPrivate, Value: accessPrivate, Description: "This computer owns the device and can add trusted keys."})
	}
	return append(items, tui.PickerItem{Name: accessOpen, Value: accessOpen, Description: "Anyone who can reach the device can use it."})
}

var promptInstallAccess = func(privateSupported bool) (string, error) {
	title := "Choose device access"
	if !privateSupported {
		title += " (Privately Owned requires a supported USB flash)"
	}
	return pickFromItems(title, installAccessItems(privateSupported))
}

func (opts *preEnrollOptions) chooseAccess(interactive, privateSupported bool) error {
	if opts.mode != preEnrollAuto || !interactive {
		return nil
	}
	choice, err := promptInstallAccess(privateSupported)
	if err != nil {
		return err
	}
	switch choice {
	case accessCloud:
		opts.mode = preEnrollChosen
	case accessPrivate:
		if !privateSupported {
			return errors.New("private ownership is unavailable for this install")
		}
		seed, err := buildOwnerKeysSeed(alsoOnPromptTerminal(os.Stdout))
		if err != nil {
			return err
		}
		opts.ownerKeys = seed
		opts.mode = preEnrollSkip
	case accessOpen:
		opts.mode = preEnrollSkip
	default:
		return fmt.Errorf("unknown device access choice %q", choice)
	}
	if choice != accessCloud {
		printAnswer(alsoOnPromptTerminal(os.Stdout), "Device access", choice, false)
	}
	return nil
}

// skipEnrollmentValue is the picker value for the explicit skip option.
const skipEnrollmentValue = "skip-enrollment"

// mapConfirmCancel converts the TUI cancel sentinel to the package-level one
// so Ctrl+C at a confirm prompt cancels the install cleanly (exit 0) instead
// of surfacing as an error.
func mapConfirmCancel(ok bool, err error) (bool, error) {
	if errors.Is(err, tui.ErrCancelled) {
		return false, ErrUserCancelled
	}
	return ok, err
}

// Interactive hooks used by the pre-enrollment flow, declared as package vars
// so unit tests can stub them (same pattern as promptDeviceName).
var (
	promptEnrollmentSession = func(items []tui.PickerItem) (string, error) {
		return pickFromItems("Select the Wendy Cloud session to use for enrollment", items)
	}
	confirmContinueUnenrolled = func() (bool, error) {
		return mapConfirmCancel(tui.Confirm("Continue installing with Unsecured / Open access?"))
	}
	// confirmInstallLogin asks a person whose CLI holds no Wendy Cloud login
	// whether to log in now, so the install can enroll the device.
	confirmInstallLogin = func() (bool, error) {
		return mapConfirmCancel(tui.ConfirmDefaultYes("Log in now and enroll this device?"))
	}
	preEnrollDeviceFn = preEnrollDevice
	preEnrollACMEFn   = preEnrollDeviceACME
)

// selectEnrollmentAuth resolves which auth session to use for pre-enrollment.
// With multiple sessions in interactive mode it presents a picker that
// includes an explicit skip option (WDY-1476). Returns (nil, nil) when the
// user chooses to skip enrollment.
func selectEnrollmentAuth(cfg *config.Config, cloudGRPC string, interactive bool) (*config.AuthConfig, error) {
	// Short-circuit for: not-logged-in, --cloud-grpc, single session, and a
	// valid persisted default. A nil picker makes the multi-session-no-default
	// case return ErrMultipleSessions so we can fall back to the skip-capable
	// picker below (WDY-1476).
	auth, err := config.ResolveAuth(cfg, cloudGRPC, nil)
	if err == nil {
		return auth, nil
	}
	if !errors.Is(err, config.ErrMultipleSessions) {
		return nil, err
	}
	if !interactive {
		return nil, err // message mentions --cloud-grpc
	}

	items := make([]tui.PickerItem, 0, len(cfg.Auth)+1)
	for i := range cfg.Auth {
		a := &cfg.Auth[i]
		name := a.CloudDashboard
		if name == "" {
			name = a.CloudGRPC
		}
		desc := a.CloudGRPC
		if len(a.Certificates) > 0 {
			desc = fmt.Sprintf("org %s — %s", config.OrganizationLabel(a.CloudGRPC, a.OrganizationKey()), a.CloudGRPC)
		}
		items = append(items, tui.PickerItem{Name: name, Description: desc, Value: strconv.Itoa(i)})
	}
	items = append(items, tui.PickerItem{
		Name:        "Use " + accessOpen,
		Description: "continue installing without enrolling this device",
		Value:       skipEnrollmentValue,
	})

	picked, err := promptEnrollmentSession(items)
	if err != nil {
		return nil, err
	}
	if picked == skipEnrollmentValue {
		return nil, nil
	}
	idx, convErr := strconv.Atoi(picked)
	if convErr != nil || idx < 0 || idx >= len(cfg.Auth) {
		return nil, fmt.Errorf("invalid session selection %q", picked)
	}
	return authEntryWithCerts(&cfg.Auth[idx])
}

// authEntryWithCerts rejects sessions that cannot enroll because they hold no
// certificate material.
func authEntryWithCerts(a *config.AuthConfig) (*config.AuthConfig, error) {
	if len(a.Certificates) == 0 {
		return nil, fmt.Errorf("auth session %s has no certificates; re-run 'wendy auth login'", a.CloudGRPC)
	}
	return a, nil
}

// resolvePreEnrollment drives the pre-enrollment step of os install. It runs
// before the image download/write, so any abort here costs the user nothing.
// Returns the provisioning JSON for the config partition, or nil when
// enrollment is skipped (user choice, auto mode without a TTY/sessions, or an
// acknowledged failure). The install must not proceed past a failed
// enrollment without explicit user acknowledgement (WDY-1476).
func resolvePreEnrollment(ctx context.Context, cfg *config.Config, opts preEnrollOptions, interactive bool, deviceName string) (*PreProvisionedState, error) {
	if opts.mode == preEnrollAuto && len(cfg.Auth) == 0 {
		return nil, nil
	}
	if err := opts.chooseAccess(interactive, false); err != nil {
		return nil, err
	}
	if opts.mode == preEnrollAuto || opts.mode == preEnrollSkip {
		return nil, nil
	}

	auth, err := selectEnrollmentAuth(cfg, opts.cloudGRPC, interactive)
	if err != nil {
		if errors.Is(err, ErrUserCancelled) {
			return nil, err
		}
		if !interactive {
			return nil, fmt.Errorf("--pre-enroll: %w", err)
		}
		fmt.Printf("Cannot pre-enroll: %v\n", err)
		return nil, ackContinueUnenrolled()
	}
	if auth == nil {
		fmt.Println(skippingInstallEnrollmentMessage)
		return nil, nil
	}

	org, orgErr := resolveOrg(ctx, auth, false)
	if orgErr != nil {
		if errors.Is(orgErr, ErrUserCancelled) {
			return nil, orgErr
		}
		if !interactive {
			return nil, fmt.Errorf("--pre-enroll: resolving organization: %w", orgErr)
		}
		fmt.Printf("Cannot resolve organization: %v\n", orgErr)
		return nil, ackContinueUnenrolled()
	}

	fmt.Printf("Pre-enrolling device with Wendy Cloud (org: %s / ID: %d)...\n", org.Name, org.ID)
	state, enrollErr := preEnrollDeviceFn(ctx, auth, deviceName, org.ID, nil)
	if enrollErr == nil {
		fmt.Println("Device pre-enrolled. It will be secure from first boot.")
		return state, nil
	}
	if !interactive {
		return nil, fmt.Errorf("--pre-enroll: pre-enrollment failed: %w", enrollErr)
	}
	fmt.Printf("Pre-enrollment failed: %v\n", enrollErr)
	return nil, ackContinueUnenrolled()
}

// skippingInstallEnrollmentMessage is what an install says when it goes on
// without enrolling the device by the person's choice.
const skippingInstallEnrollmentMessage = "Skipping enrollment. The device will boot unenrolled; run 'wendy device enroll' after first boot."

// A declined sign-in can only lead to an Open install with the user's agreement.
func prepareInstallEnrollmentAuth(ctx context.Context, auth *config.AuthConfig) (*config.AuthConfig, error) {
	fresh, err := prepareEnrollmentAuth(ctx, auth)
	if errors.As(err, new(enrollmentSignInDeclinedError)) {
		return nil, ackContinueUnenrolled()
	}
	return fresh, err
}

func printCloudAccessAnswer(auth *config.AuthConfig) {
	answer := accessCloud
	if org := strings.TrimSpace(tui.StripControl(agentdial.CachedCloudOrganizationName(auth))); org != "" {
		answer += " (" + org + ")"
	}
	printAnswer(alsoOnPromptTerminal(os.Stdout), "Device access", answer, false)
}

// Recovery installs have already chosen access so they can seed the owner key.
func chooseInstallEnrollment(ctx context.Context, cfg *config.Config, opts preEnrollOptions, interactive bool) (*config.Config, error) {
	if err := opts.chooseAccess(interactive, false); err != nil {
		return nil, err
	}
	if opts.mode == preEnrollSkip || opts.mode == preEnrollAuto {
		return nil, nil
	}
	if len(cfg.Auth) == 0 {
		return loginForInstallEnrollment(ctx, cfg, opts, interactive)
	}
	return cfg, nil
}

// The Cloud picker choice requests login. An explicit --pre-enroll flag
// still offers to log in before starting the browser flow.
func loginForInstallEnrollment(ctx context.Context, cfg *config.Config, opts preEnrollOptions, interactive bool) (*config.Config, error) {
	if !interactive || opts.cloudGRPC != "" {
		return cfg, nil
	}
	fmt.Println("Log in to Wendy Cloud to enroll this device.")
	if opts.mode != preEnrollChosen {
		ok, err := confirmInstallLogin()
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ackContinueUnenrolled()
		}
	}
	err := relogin(ctx, nil)
	if ctx.Err() != nil {
		// Ctrl+C during the login stops the install, not just the enrollment.
		return nil, ErrUserCancelled
	}
	if err != nil {
		fmt.Printf("Login failed: %v\n", err)
		return nil, ackContinueUnenrolled()
	}
	fresh, err := config.Load()
	if err == nil && len(fresh.Auth) == 0 {
		err = errors.New("the login did not save a session")
	}
	if err != nil {
		fmt.Printf("Cannot pre-enroll: %v\n", err)
		return nil, ackContinueUnenrolled()
	}
	return fresh, nil
}

// ackContinueUnenrolled pauses for explicit confirmation before continuing an
// install whose enrollment step failed. Returns ErrUserCancelled when the
// user declines, nil when they accept.
func ackContinueUnenrolled() error {
	ok, err := confirmContinueUnenrolled()
	if err != nil {
		return err
	}
	if !ok {
		return ErrUserCancelled
	}
	fmt.Println("Continuing without enrollment. Run 'wendy device enroll' after first boot.")
	return nil
}

// resolveACMEPreEnrollment is the EAB pre-enroll for full-OS install images
// (disk/Orin/Thor). It parallels resolvePreEnrollment's session-selection and
// abort UX but mints an EAB credential via DeviceEnrollmentService.EnrollDevice
// instead of the retired v1 token+certificate path, and drops the org lookup:
// the tenant rides in the operator session's signed identity. The ESP32/litepb
// install uses resolveLiteInstallEnrollment and enrolls over USB after reboot
// with a device challenge. Returns nil to bake nothing. A blank *deviceName is
// settled before the mint and written back, so the device is given the name
// Cloud reserved.
func resolveACMEPreEnrollment(ctx context.Context, cfg *config.Config, opts preEnrollOptions, interactive bool, deviceName *string) (*acmeEnrollmentBake, error) {
	plan, err := planACMEPreEnrollment(ctx, cfg, opts, interactive)
	if err != nil || plan == nil {
		return nil, err
	}
	name, err := resolveInstallDeviceName(ctx, *deviceName, plan.auth, true)
	if err != nil {
		return nil, err
	}
	*deviceName = name
	return plan.mint(ctx, deviceName)
}

// acmePreEnrollPlan is a settled choice to pre-enroll with auth; nothing has
// been reserved in Cloud yet.
type acmePreEnrollPlan struct {
	auth        *config.AuthConfig
	interactive bool
}

// planACMEPreEnrollment asks whether to pre-enroll and with which session.
// Before the image is written, the person may log in or replace an expired
// certificate. Nothing is reserved in Cloud; a nil plan bakes nothing.
func planACMEPreEnrollment(ctx context.Context, cfg *config.Config, opts preEnrollOptions, interactive bool) (*acmePreEnrollPlan, error) {
	cfg, err := chooseInstallEnrollment(ctx, cfg, opts, interactive)
	if err != nil || cfg == nil {
		return nil, err
	}

	auth, err := selectEnrollmentAuth(cfg, opts.cloudGRPC, interactive)
	if err == nil && auth != nil {
		auth, err = prepareInstallEnrollmentAuth(ctx, auth)
		if err == nil && auth == nil {
			return nil, nil
		}
	}
	if err != nil {
		if errors.Is(err, ErrUserCancelled) {
			return nil, err
		}
		if !interactive {
			return nil, fmt.Errorf("--pre-enroll: %w", err)
		}
		fmt.Printf("Cannot pre-enroll: %v\n", err)
		return nil, ackContinueUnenrolled()
	}
	if auth == nil {
		fmt.Println(skippingInstallEnrollmentMessage)
		return nil, nil
	}
	if opts.mode != preEnrollForced {
		printCloudAccessAnswer(auth)
	}
	return &acmePreEnrollPlan{auth: auth, interactive: interactive}, nil
}

// mint reserves *deviceName in Cloud and returns the EAB credential to bake.
// Without a terminal a failure ends the install; with one the person may
// continue unenrolled, which returns nil. A name another device holds is asked
// again, and the new name is written back to *deviceName.
func (p *acmePreEnrollPlan) mint(ctx context.Context, deviceName *string) (*acmeEnrollmentBake, error) {
	asked := *deviceName
	var state *acmeEnrollmentBake
	retry := nameRetry{interactive: p.interactive, noTTYHint: noTTYHintInstall, validate: validateDeviceName, maxLen: maxDeviceNameLen, org: agentdial.CachedCloudOrganizationName(p.auth)}
	enrollErr := retryTakenDeviceName(deviceName, retry, func(name string) (err error) {
		state, err = preEnrollACMEFn(ctx, p.auth, name)
		return err
	})
	if errors.Is(enrollErr, tui.ErrCancelled) {
		return nil, ackContinueUnenrolled()
	}
	if errors.As(enrollErr, new(nameTakenError)) {
		return nil, enrollErr
	}
	if enrollErr == nil {
		if *deviceName != asked {
			printNameAnswer(*deviceName)
		}
		installDone(os.Stdout, "Cloud enrollment reserved")
		return state, nil
	}
	if !p.interactive {
		return nil, fmt.Errorf("--pre-enroll: pre-enrollment failed: %w", enrollErr)
	}
	fmt.Printf("Pre-enrollment failed: %v\n", enrollErr)
	return nil, ackContinueUnenrolled()
}
