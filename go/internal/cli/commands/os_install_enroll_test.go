//go:build darwin || linux || windows

package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// stubEnrollPrompts replaces the interactive hooks used by the enrollment
// flow and restores them on cleanup. Each stub fails the test if invoked,
// so individual tests override only the hooks they expect to fire.
func stubEnrollPrompts(t *testing.T) {
	t.Helper()
	origSession := promptEnrollmentSession
	origAccess := promptInstallAccess
	promptInstallAccess = func(bool) (string, error) {
		t.Fatal("unexpected access picker")
		return "", nil
	}
	origContinue := confirmContinueUnenrolled
	origEnroll := preEnrollDeviceFn
	origResolveOrg := resolveOrgFn
	promptEnrollmentSession = func([]tui.PickerItem) (string, error) {
		t.Fatal("unexpected session picker")
		return "", nil
	}
	confirmContinueUnenrolled = func() (bool, error) {
		t.Fatal("unexpected continue-unenrolled confirm")
		return false, nil
	}
	preEnrollDeviceFn = func(context.Context, *config.AuthConfig, string, int32, PreEnrollDialer) (*PreProvisionedState, error) {
		t.Fatal("unexpected enrollment call")
		return nil, nil
	}
	origACME := preEnrollACMEFn
	preEnrollACMEFn = func(context.Context, *config.AuthConfig, string) (*acmeEnrollmentBake, error) {
		t.Fatal("unexpected ACME enrollment call")
		return nil, nil
	}
	origName := promptDeviceName
	promptDeviceName = func(string, string, tui.ValidateFunc) (string, error) {
		t.Fatal("unexpected device-name prompt")
		return "", nil
	}
	origLogin := confirmInstallLogin
	confirmInstallLogin = func() (bool, error) {
		t.Fatal("unexpected login question")
		return false, nil
	}
	origNames := orgDeviceNamesFn
	orgDeviceNamesFn = func(context.Context, *config.AuthConfig) ([]string, error) { return nil, nil }
	origNameDefault := promptDeviceNameDefault
	promptDeviceNameDefault = func(string, string, string, tui.ValidateFunc) (string, error) {
		t.Fatal("unexpected device-name prompt")
		return "", nil
	}
	// Default org resolver returns a stable test org so tests that reach
	// preEnrollDeviceFn don't need a live cloud connection.
	resolveOrgFn = func(_ context.Context, _ *config.AuthConfig, _ bool) (OrgResolution, error) {
		return OrgResolution{ID: 7, Name: "Test Org"}, nil
	}
	t.Cleanup(func() {
		promptEnrollmentSession = origSession
		promptInstallAccess = origAccess
		confirmContinueUnenrolled = origContinue
		preEnrollDeviceFn = origEnroll
		preEnrollACMEFn = origACME
		promptDeviceName = origName
		confirmInstallLogin = origLogin
		promptDeviceNameDefault = origNameDefault
		orgDeviceNamesFn = origNames
		resolveOrgFn = origResolveOrg
	})
}

func twoSessionConfig() *config.Config {
	return &config.Config{Auth: []config.AuthConfig{
		{
			CloudDashboard: "https://cloud.wendy.dev",
			CloudGRPC:      "prod.example.com:443",
			Certificates:   []config.CertificateInfo{{OrganizationID: 7}},
		},
		{
			CloudDashboard: "http://localhost:3000",
			CloudGRPC:      "localhost:50051",
			Certificates:   []config.CertificateInfo{{OrganizationID: 1}},
		},
	}}
}

func TestSelectEnrollmentAuthNoSessions(t *testing.T) {
	stubEnrollPrompts(t)
	_, err := selectEnrollmentAuth(&config.Config{}, "", true)
	if err == nil || !strings.Contains(err.Error(), "not logged in") {
		t.Fatalf("expected not-logged-in error, got %v", err)
	}
}

func TestSelectEnrollmentAuthSingleSession(t *testing.T) {
	stubEnrollPrompts(t)
	cfg := &config.Config{Auth: []config.AuthConfig{{
		CloudGRPC:    "prod.example.com:443",
		Certificates: []config.CertificateInfo{{OrganizationID: 7}},
	}}}
	auth, err := selectEnrollmentAuth(cfg, "", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if auth == nil || auth.CloudGRPC != "prod.example.com:443" {
		t.Fatalf("got %+v; want the single session", auth)
	}
}

func TestSelectEnrollmentAuthSingleSessionNoCerts(t *testing.T) {
	stubEnrollPrompts(t)
	cfg := &config.Config{Auth: []config.AuthConfig{{CloudGRPC: "prod.example.com:443"}}}
	_, err := selectEnrollmentAuth(cfg, "", true)
	if err == nil || !strings.Contains(err.Error(), "no certificates") {
		t.Fatalf("expected no-certificates error, got %v", err)
	}
}

func TestSelectEnrollmentAuthCloudGRPCFlag(t *testing.T) {
	stubEnrollPrompts(t)
	auth, err := selectEnrollmentAuth(twoSessionConfig(), "localhost:50051", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if auth == nil || auth.CloudGRPC != "localhost:50051" {
		t.Fatalf("got %+v; want the localhost session", auth)
	}
}

func TestSelectEnrollmentAuthCloudGRPCFlagNoMatch(t *testing.T) {
	stubEnrollPrompts(t)
	_, err := selectEnrollmentAuth(twoSessionConfig(), "missing.example.com:443", true)
	if err == nil || !strings.Contains(err.Error(), "no auth session for missing.example.com:443") {
		t.Fatalf("expected no-session error, got %v", err)
	}
}

func TestSelectEnrollmentAuthMultipleNonInteractive(t *testing.T) {
	stubEnrollPrompts(t)
	_, err := selectEnrollmentAuth(twoSessionConfig(), "", false)
	if err == nil || !strings.Contains(err.Error(), "--cloud-grpc") {
		t.Fatalf("expected multi-session error mentioning --cloud-grpc, got %v", err)
	}
}

func TestSelectEnrollmentAuthMultipleInteractivePicker(t *testing.T) {
	stubEnrollPrompts(t)
	var gotItems []tui.PickerItem
	promptEnrollmentSession = func(items []tui.PickerItem) (string, error) {
		gotItems = items
		return "1", nil // second session
	}

	auth, err := selectEnrollmentAuth(twoSessionConfig(), "", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if auth == nil || auth.CloudGRPC != "localhost:50051" {
		t.Fatalf("got %+v; want the localhost session", auth)
	}
	if len(gotItems) != 3 {
		t.Fatalf("picker should list 2 sessions + skip, got %d items", len(gotItems))
	}
	last := gotItems[len(gotItems)-1]
	if last.Value != skipEnrollmentValue {
		t.Fatalf("last picker item should be the skip option, got %+v", last)
	}
	if !strings.Contains(gotItems[0].Description, "org 7") {
		t.Errorf("session items should show the org id, got %q", gotItems[0].Description)
	}
}

func TestSelectEnrollmentAuthSkipOption(t *testing.T) {
	stubEnrollPrompts(t)
	promptEnrollmentSession = func([]tui.PickerItem) (string, error) {
		return skipEnrollmentValue, nil
	}
	auth, err := selectEnrollmentAuth(twoSessionConfig(), "", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if auth != nil {
		t.Fatalf("skip must return nil auth, got %+v", auth)
	}
}

func TestSelectEnrollmentAuthPickerCancelled(t *testing.T) {
	stubEnrollPrompts(t)
	promptEnrollmentSession = func([]tui.PickerItem) (string, error) {
		return "", ErrUserCancelled
	}
	_, err := selectEnrollmentAuth(twoSessionConfig(), "", true)
	if !errors.Is(err, ErrUserCancelled) {
		t.Fatalf("expected ErrUserCancelled, got %v", err)
	}
}

func TestResolvePreEnrollmentSkipMode(t *testing.T) {
	stubEnrollPrompts(t)
	prov, err := resolvePreEnrollment(context.Background(), twoSessionConfig(), preEnrollOptions{mode: preEnrollSkip}, true, "dev")
	if err != nil || prov != nil {
		t.Fatalf("skip mode must be a no-op, got %v / %v", prov, err)
	}
}

func TestResolvePreEnrollmentAutoNonInteractive(t *testing.T) {
	stubEnrollPrompts(t)
	prov, err := resolvePreEnrollment(context.Background(), twoSessionConfig(), preEnrollOptions{mode: preEnrollAuto}, false, "dev")
	if err != nil || prov != nil {
		t.Fatalf("auto mode without a TTY must be a no-op, got %v / %v", prov, err)
	}
}

func TestResolvePreEnrollmentAutoNoSessions(t *testing.T) {
	stubEnrollPrompts(t)
	prov, err := resolvePreEnrollment(context.Background(), &config.Config{}, preEnrollOptions{mode: preEnrollAuto}, true, "dev")
	if err != nil || prov != nil {
		t.Fatalf("auto mode without sessions must be a no-op, got %v / %v", prov, err)
	}
}

func TestResolvePreEnrollmentAutoDeclined(t *testing.T) {
	stubEnrollPrompts(t)
	promptInstallAccess = func(bool) (string, error) { return accessOpen, nil }
	prov, err := resolvePreEnrollment(context.Background(), twoSessionConfig(), preEnrollOptions{mode: preEnrollAuto}, true, "dev")
	if err != nil || prov != nil {
		t.Fatalf("declining the pre-enroll offer must be a no-op, got %v / %v", prov, err)
	}
}

func TestResolvePreEnrollmentSuccess(t *testing.T) {
	stubEnrollPrompts(t)
	promptInstallAccess = func(bool) (string, error) { return accessCloud, nil }
	promptEnrollmentSession = func([]tui.PickerItem) (string, error) { return "0", nil }
	preEnrollDeviceFn = func(_ context.Context, auth *config.AuthConfig, name string, _ int32, _ PreEnrollDialer) (*PreProvisionedState, error) {
		if auth.CloudGRPC != "prod.example.com:443" {
			t.Fatalf("enrolled against %s; want the picked session", auth.CloudGRPC)
		}
		if name != "dev" {
			t.Fatalf("device name %q; want dev", name)
		}
		return &PreProvisionedState{Enrolled: true}, nil
	}

	prov, err := resolvePreEnrollment(context.Background(), twoSessionConfig(), preEnrollOptions{mode: preEnrollAuto}, true, "dev")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if prov == nil || !prov.Enrolled {
		t.Fatalf("got %+v; want enrolled provisioning state", prov)
	}
}

func TestResolvePreEnrollmentUserSkips(t *testing.T) {
	stubEnrollPrompts(t)
	promptInstallAccess = func(bool) (string, error) { return accessCloud, nil }
	promptEnrollmentSession = func([]tui.PickerItem) (string, error) { return skipEnrollmentValue, nil }

	prov, err := resolvePreEnrollment(context.Background(), twoSessionConfig(), preEnrollOptions{mode: preEnrollAuto}, true, "dev")
	if err != nil || prov != nil {
		t.Fatalf("explicit skip must continue without JSON, got %v / %v", prov, err)
	}
}

func TestResolvePreEnrollmentFailureAcknowledged(t *testing.T) {
	stubEnrollPrompts(t)
	promptInstallAccess = func(bool) (string, error) { return accessCloud, nil }
	promptEnrollmentSession = func([]tui.PickerItem) (string, error) { return "0", nil }
	preEnrollDeviceFn = func(context.Context, *config.AuthConfig, string, int32, PreEnrollDialer) (*PreProvisionedState, error) {
		return nil, errors.New("cloud unreachable")
	}
	confirmContinueUnenrolled = func() (bool, error) { return true, nil }

	prov, err := resolvePreEnrollment(context.Background(), twoSessionConfig(), preEnrollOptions{mode: preEnrollAuto}, true, "dev")
	if err != nil || prov != nil {
		t.Fatalf("acknowledged failure must continue without JSON, got %v / %v", prov, err)
	}
}

func TestResolvePreEnrollmentFailureDeclinedCancelsInstall(t *testing.T) {
	stubEnrollPrompts(t)
	promptInstallAccess = func(bool) (string, error) { return accessCloud, nil }
	promptEnrollmentSession = func([]tui.PickerItem) (string, error) { return "0", nil }
	preEnrollDeviceFn = func(context.Context, *config.AuthConfig, string, int32, PreEnrollDialer) (*PreProvisionedState, error) {
		return nil, errors.New("cloud unreachable")
	}
	confirmContinueUnenrolled = func() (bool, error) { return false, nil }

	_, err := resolvePreEnrollment(context.Background(), twoSessionConfig(), preEnrollOptions{mode: preEnrollAuto}, true, "dev")
	if !errors.Is(err, ErrUserCancelled) {
		t.Fatalf("declining must cancel the install, got %v", err)
	}
}

func TestResolvePreEnrollmentForcedNonInteractiveFailureIsFatal(t *testing.T) {
	stubEnrollPrompts(t)
	cfg := &config.Config{Auth: []config.AuthConfig{{
		CloudGRPC:    "prod.example.com:443",
		Certificates: []config.CertificateInfo{{OrganizationID: 7}},
	}}}
	preEnrollDeviceFn = func(context.Context, *config.AuthConfig, string, int32, PreEnrollDialer) (*PreProvisionedState, error) {
		return nil, errors.New("cloud unreachable")
	}

	_, err := resolvePreEnrollment(context.Background(), cfg, preEnrollOptions{mode: preEnrollForced}, false, "dev")
	if err == nil || !strings.Contains(err.Error(), "--pre-enroll") {
		t.Fatalf("non-interactive --pre-enroll failure must be fatal, got %v", err)
	}
}

func TestResolvePreEnrollmentForcedNonInteractiveMultiSession(t *testing.T) {
	stubEnrollPrompts(t)
	_, err := resolvePreEnrollment(context.Background(), twoSessionConfig(), preEnrollOptions{mode: preEnrollForced}, false, "dev")
	if err == nil || !strings.Contains(err.Error(), "--cloud-grpc") {
		t.Fatalf("expected fatal multi-session error mentioning --cloud-grpc, got %v", err)
	}
}

func TestResolvePreEnrollmentForcedSkipsConfirm(t *testing.T) {
	stubEnrollPrompts(t)
	// Forced enrollment bypasses the access picker.
	promptEnrollmentSession = func([]tui.PickerItem) (string, error) { return "0", nil }
	preEnrollDeviceFn = func(context.Context, *config.AuthConfig, string, int32, PreEnrollDialer) (*PreProvisionedState, error) {
		return &PreProvisionedState{}, nil
	}
	if _, err := resolvePreEnrollment(context.Background(), twoSessionConfig(), preEnrollOptions{mode: preEnrollForced}, true, "dev"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSelectEnrollmentAuthUsesDefault(t *testing.T) {
	stubEnrollPrompts(t) // picker stub fails the test if invoked
	cfg := twoSessionConfig()
	cfg.DefaultCloudGRPC = "localhost:50051"
	auth, err := selectEnrollmentAuth(cfg, "", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if auth == nil || auth.CloudGRPC != "localhost:50051" {
		t.Fatalf("default should be used without the picker, got %+v", auth)
	}
}

func TestMapConfirmCancel(t *testing.T) {
	if _, err := mapConfirmCancel(false, tui.ErrCancelled); !errors.Is(err, ErrUserCancelled) {
		t.Fatalf("tui.ErrCancelled must map to ErrUserCancelled, got %v", err)
	}
	if ok, err := mapConfirmCancel(true, nil); !ok || err != nil {
		t.Fatalf("clean result must pass through, got %v / %v", ok, err)
	}
	otherErr := errors.New("boom")
	if _, err := mapConfirmCancel(false, otherErr); !errors.Is(err, otherErr) {
		t.Fatalf("other errors must pass through, got %v", err)
	}
}

func TestResolvePreEnrollmentConfirmCancelled(t *testing.T) {
	stubEnrollPrompts(t)
	promptInstallAccess = func(bool) (string, error) { return "", ErrUserCancelled }

	_, err := resolvePreEnrollment(context.Background(), twoSessionConfig(), preEnrollOptions{mode: preEnrollAuto}, true, "dev")
	if !errors.Is(err, ErrUserCancelled) {
		t.Fatalf("cancel at the pre-enroll confirm must cancel the install, got %v", err)
	}
}

func TestResolvePreEnrollmentAuthErrorInteractiveAsksToContinue(t *testing.T) {
	stubEnrollPrompts(t)
	// Single session without certificates: selection fails, user accepts
	// continuing unenrolled.
	cfg := &config.Config{Auth: []config.AuthConfig{{CloudGRPC: "prod.example.com:443"}}}
	promptInstallAccess = func(bool) (string, error) { return accessCloud, nil }
	confirmContinueUnenrolled = func() (bool, error) { return true, nil }

	prov, err := resolvePreEnrollment(context.Background(), cfg, preEnrollOptions{mode: preEnrollAuto}, true, "dev")
	if err != nil || prov != nil {
		t.Fatalf("acknowledged auth failure must continue without JSON, got %v / %v", prov, err)
	}
}

func TestACMEPreEnrollmentBakesEABMaterial(t *testing.T) {
	stubEnrollPrompts(t)
	want := &acmeEnrollmentBake{
		DirectoryURL: "https://acme.dev.pki.wendy.sh/" + testOperatorTenant + "/acme/directory",
		DeviceID:     "11111111-1111-4111-8111-111111111111",
		EABKeyID:     "eab-id",
		EABHMACKey:   strings.Repeat("ab", 32),
		CloudHost:    "prod.example.com:443",
	}
	var gotAuth *config.AuthConfig
	var gotName string
	preEnrollACMEFn = func(_ context.Context, auth *config.AuthConfig, name string) (*acmeEnrollmentBake, error) {
		gotAuth, gotName = auth, name
		return want, nil
	}
	name := "dev"
	var got *acmeEnrollmentBake
	out, err := captureCommandStdout(t, func() error {
		var err error
		got, err = resolveACMEPreEnrollment(context.Background(), validSessionConfig(t),
			preEnrollOptions{mode: preEnrollForced, cloudGRPC: "prod.example.com:443"}, false, &name)
		return err
	})
	if err != nil {
		t.Fatalf("resolveACMEPreEnrollment: %v", err)
	}
	if !strings.Contains(out, "✓ Cloud enrollment reserved") || strings.Contains(out, "Automatic ACME enrollment requires") || strings.Contains(out, "Pre-enrolling device with Wendy Cloud") {
		t.Fatalf("output %q; want one short reserved line", out)
	}
	if got != want {
		t.Fatalf("bake = %#v, want %#v", got, want)
	}
	if gotName != "dev" || name != "dev" || gotAuth == nil || gotAuth.CloudGRPC != "prod.example.com:443" {
		t.Fatalf("mint got auth=%v name=%q (install name %q)", gotAuth, gotName, name)
	}
	// The baked JSON is the on-disk contract the device consumes on first boot:
	// the first four keys must match acmeenroll.Config's tags, plus cloudHost.
	blob, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, frag := range []string{
		`"directoryURL":"https://acme.dev.pki.wendy.sh/`,
		`"deviceID":"11111111-1111-4111-8111-111111111111"`,
		`"eabKeyID":"eab-id"`,
		`"eabHMACKey":"` + strings.Repeat("ab", 32) + `"`,
		`"cloudHost":"prod.example.com:443"`,
	} {
		if !strings.Contains(string(blob), frag) {
			t.Errorf("acme-enrollment.json missing %s; got %s", frag, blob)
		}
	}
}

// validSessionConfig is twoSessionConfig with a certificate valid for a day on
// the prod.example.com session: the install checks it before enrolling.
func validSessionConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := twoSessionConfig()
	cfg.Auth[0].Certificates[0].PemCertificate = testCertPEM(t, time.Now().Add(24*time.Hour))
	return cfg
}

// cloudAcceptsDeviceName is EnrollDeviceRequest.name's rule (WDY-3016):
// lowercase, letter-led, at most 63 characters, no trailing hyphen.
func cloudAcceptsDeviceName(name string) bool {
	return regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`).MatchString(name) && !strings.HasSuffix(name, "-")
}

// A blank device name ("empty = auto-generate") used to reach Cloud's
// EnrollDevice as "", which Cloud refuses (WDY-3939 #13). Pre-enrolling has to
// settle on a name first, and the device has to be given that same name, so
// its hostname and its Cloud row agree.
func TestProvisioningJSONBlankNameReservesTheNameItBakes(t *testing.T) {
	stubEnrollPrompts(t)
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	t.Setenv("WENDY_SECRET_STORE", "file")
	cloud := &oidcEnrollmentServer{response: &cloudpbv2.EnrollDeviceResponse{CredentialKind: "eab", EabKeyId: "eab-id", EabHmacKey: strings.Repeat("ab", 32)}}
	_, host := enrollmentServers(t, cloud, &acmeProvisioningServer{})
	auth := oidcEnrollmentAuth(t)
	auth.CloudGRPC = host
	if err := config.Save(&config.Config{Auth: []config.AuthConfig{*auth}}); err != nil {
		t.Fatal(err)
	}
	origInteractive := isInteractiveTerminalFn
	t.Cleanup(func() { isInteractiveTerminalFn = origInteractive })
	isInteractiveTerminalFn = func() bool { return true }
	// Select Cloud Enrolled in the access picker.
	promptInstallAccess = func(bool) (string, error) { return accessCloud, nil }
	preEnrollACMEFn = preEnrollDeviceACME
	promptDeviceName = func(_, _ string, validate tui.ValidateFunc) (string, error) {
		if validate("") == nil {
			t.Error("the pre-enroll name prompt accepts an empty name")
		}
		return "lab-box", nil
	}

	name := ""
	provJSON, err := resolveProvisioningJSON(context.Background(), preEnrollOptions{mode: preEnrollAuto}, &name)
	if err != nil {
		t.Fatalf("resolveProvisioningJSON: %v", err)
	}
	if cloud.req == nil {
		t.Fatal("no EnrollDevice request reached Cloud")
	}
	sent := cloud.req.GetName()
	if sent != "lab-box" || !cloudAcceptsDeviceName(sent) {
		t.Fatalf("EnrollDevice name = %q, want the prompted %q", sent, "lab-box")
	}
	if name != sent {
		t.Fatalf("the install would bake device name %q, but Cloud reserved %q", name, sent)
	}

	// The callers write that same name to the config partition.
	dir := t.TempDir()
	if err := writeConfigFiles(dir, configAgent{}, nil, name, provJSON); err != nil {
		t.Fatal(err)
	}
	conf, err := os.ReadFile(filepath.Join(dir, "wendy.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(conf), "[device]\nname = "+sent+"\n") {
		t.Fatalf("wendy.conf does not name the device %q:\n%s", sent, conf)
	}
	if _, err := os.Stat(filepath.Join(dir, "acme-enrollment.json")); err != nil {
		t.Fatalf("the EAB credential was not baked: %v", err)
	}
}

// Without a terminal there is no one to ask, so --pre-enroll needs
// --device-name before any credential is minted.
func TestACMEPreEnrollmentForcedNonInteractiveBlankNameNeedsDeviceName(t *testing.T) {
	stubEnrollPrompts(t) // preEnrollACMEFn and promptDeviceName fail the test if called
	name := ""
	_, err := resolveACMEPreEnrollment(context.Background(), validSessionConfig(t),
		preEnrollOptions{mode: preEnrollForced, cloudGRPC: "prod.example.com:443"}, false, &name)
	if err == nil || !strings.Contains(err.Error(), "--device-name") {
		t.Fatalf("err = %v, want one naming --device-name", err)
	}
}

// Declining pre-enrollment keeps the blank name: the device names itself on
// first boot, as the prompt promised.
func TestACMEPreEnrollmentDeclinedKeepsBlankName(t *testing.T) {
	stubEnrollPrompts(t)
	promptInstallAccess = func(bool) (string, error) { return accessOpen, nil }
	name := ""
	got, err := resolveACMEPreEnrollment(context.Background(), twoSessionConfig(),
		preEnrollOptions{mode: preEnrollAuto}, true, &name)
	if err != nil || got != nil || name != "" {
		t.Fatalf("bake=%v err=%v name=%q; want nil, nil and a blank name", got, err, name)
	}
}

func TestACMEPreEnrollmentSkips(t *testing.T) {
	stubEnrollPrompts(t)
	name := "dev"
	got, err := resolveACMEPreEnrollment(context.Background(), twoSessionConfig(),
		preEnrollOptions{mode: preEnrollSkip}, true, &name)
	if err != nil || got != nil {
		t.Fatalf("skip: bake=%v err=%v; want nil,nil", got, err)
	}
}

// takenFirst enrolls every name but taken, which Cloud refuses as held by
// another device; it records the names tried.
func takenFirst(t *testing.T, taken string) *[]string {
	t.Helper()
	var tried []string
	preEnrollACMEFn = func(_ context.Context, _ *config.AuthConfig, name string) (*acmeEnrollmentBake, error) {
		tried = append(tried, name)
		if name == taken {
			return nil, fmt.Errorf("Cloud refused this enrollment before minting anything, so no credential was spent: %w: %w",
				cloudenroll.ErrDeviceNameTaken, status.Error(codes.AlreadyExists, "another device in this organization is already named "+taken))
		}
		return &acmeEnrollmentBake{DeviceID: "d"}, nil
	}
	return &tried
}

// A taken name asks for another one and tries again; the new name is what
// the install then writes, and nothing else is asked.
func TestPreEnrollAsksAnotherNameWhenTaken(t *testing.T) {
	stubEnrollPrompts(t)
	tried := takenFirst(t, "hackathon-display")
	promptDeviceNameDefault = func(_, _, def string, _ tui.ValidateFunc) (string, error) { return def, nil }
	name := "hackathon-display"
	var out []byte
	stdout := captureStdout(t, func() {
		var err error
		out, err = mintProvisioningJSON(context.Background(), &acmePreEnrollPlan{auth: &config.AuthConfig{}, interactive: true}, &name)
		if err != nil {
			t.Fatal(err)
		}
	})
	if name != "hackathon-display-2" || len(out) == 0 || fmt.Sprint(*tried) != "[hackathon-display hackathon-display-2]" {
		t.Fatalf("name %q, tried %v", name, *tried)
	}
	if !strings.Contains(stdout, "Another device in your organization already uses hackathon-display.") || strings.Contains(stdout, "rpc error") ||
		!strings.Contains(stdout, "? Device name: hackathon-display-2") {
		t.Fatalf("output:\n%s", stdout)
	}
}

// Without a terminal a taken name ends the install with the short message
// and the one next step.
func TestPreEnrollTakenNameWithoutTerminal(t *testing.T) {
	stubEnrollPrompts(t)
	takenFirst(t, "hackathon-display")
	name := "hackathon-display"
	_, err := mintProvisioningJSON(context.Background(), &acmePreEnrollPlan{auth: &config.AuthConfig{}}, &name)
	want := "Another device in your organization already uses hackathon-display. Pass a different --device-name.\n  If that is this device's old entry, remove it with: wendy cloud device unenroll --device hackathon-display"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v", err)
	}
}

// Stopping at the new-name question keeps the existing way out: continue
// without enrollment, or cancel the install.
func TestPreEnrollTakenNameStopKeepsTheWayOut(t *testing.T) {
	stubEnrollPrompts(t)
	takenFirst(t, "hackathon-display")
	promptDeviceNameDefault = func(string, string, string, tui.ValidateFunc) (string, error) { return "", tui.ErrCancelled }
	asked := false
	confirmContinueUnenrolled = func() (bool, error) { asked = true; return false, nil }
	name := "hackathon-display"
	_, err := mintProvisioningJSON(context.Background(), &acmePreEnrollPlan{auth: &config.AuthConfig{}, interactive: true}, &name)
	if !asked || !errors.Is(err, ErrUserCancelled) {
		t.Fatalf("asked %v, err %v", asked, err)
	}
}

// An install checks the session's certificate when enrollment is chosen, before
// anything is downloaded, built or written, as 'wendy device enroll' does: an
// expired certificate is offered a new sign-in, and declining it installs
// without enrollment, with no further question.
func TestInstallEnrollmentChecksTheCertificateWhenChosen(t *testing.T) {
	resolvers := map[string]func(context.Context, *config.Config, preEnrollOptions, bool) (*config.AuthConfig, error){
		"full OS": func(ctx context.Context, cfg *config.Config, opts preEnrollOptions, interactive bool) (*config.AuthConfig, error) {
			plan, err := planACMEPreEnrollment(ctx, cfg, opts, interactive)
			if plan == nil {
				return nil, err
			}
			return plan.auth, err
		},
		"Wendy Lite": resolveLiteInstallEnrollment,
	}
	for kind, resolve := range resolvers {
		for _, tc := range []struct {
			name        string
			mode        preEnrollMode
			interactive bool
			signIn      bool  // the answer to "Sign in again now?"
			loginErr    error // the sign-in's failure
			ack         bool  // the answer to "Continue installing without enrollment?"
		}{
			{name: "signed in again", mode: preEnrollAuto, interactive: true, signIn: true},
			{name: "sign-in declined", mode: preEnrollAuto, interactive: true, ack: true},
			{name: "sign-in failed", mode: preEnrollAuto, interactive: true, signIn: true, loginErr: errors.New("browser login cancelled"), ack: true},
			{name: "forced without a terminal", mode: preEnrollForced},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				stubEnrollPrompts(t)
				withStubbedReloginDeps(t, tc.interactive, false, tc.signIn, nil)
				auth := expiredEnrollmentAuth(t)
				auth.CloudGRPC = "grpc.wendy.sh:443"
				seedConfig(t, &config.Config{Auth: []config.AuthConfig{*auth}})
				freshPEM := testCertPEM(t, time.Now().Add(time.Hour))
				logins := 0
				stubEnrollmentLogin(t, func(context.Context, oidcLoginOptions) error {
					logins++
					if tc.loginErr != nil {
						return tc.loginErr
					}
					fresh := *auth
					fresh.Certificates = append([]config.CertificateInfo(nil), auth.Certificates...)
					fresh.Certificates[0].PemCertificate = freshPEM
					return config.Save(&config.Config{Auth: []config.AuthConfig{fresh}})
				})
				promptInstallAccess = func(bool) (string, error) { return accessCloud, nil }
				acks := 0
				confirmContinueUnenrolled = func() (bool, error) {
					acks++
					return tc.ack, nil
				}
				names := 0
				promptDeviceName = func(string, string, tui.ValidateFunc) (string, error) {
					names++
					return "lab-box", nil
				}

				got, err := resolve(context.Background(), &config.Config{Auth: []config.AuthConfig{*auth}}, preEnrollOptions{mode: tc.mode}, tc.interactive)

				wantLogins, wantAcks := 0, 0
				switch tc.name {
				case "signed in again":
					wantLogins = 1
					if err != nil || got == nil || got.Certificates[0].PemCertificate != freshPEM {
						t.Fatalf("session = %v, error = %v; want the new certificate", got, err)
					}
				case "sign-in declined":
					wantAcks = 1
					if err != nil || got != nil {
						t.Fatalf("session = %v, error = %v; want the install to go on without enrollment", got, err)
					}
					if names != 0 {
						t.Fatal("asked for a device name to enroll after enrollment was declined")
					}
				case "sign-in failed":
					wantLogins, wantAcks = 1, 1
					if err != nil || got != nil {
						t.Fatalf("session = %v, error = %v; want the acknowledged install to go on without enrollment", got, err)
					}
				case "forced without a terminal":
					if got != nil || !errors.Is(err, cloudaccess.ErrCertExpired) || !strings.Contains(err.Error(), "--pre-enroll:") {
						t.Fatalf("session = %v, error = %v; want the expiry before anything is written", got, err)
					}
				}
				if logins != wantLogins || acks != wantAcks {
					t.Fatalf("sign-ins = %d, continue-unenrolled questions = %d; want %d and %d", logins, acks, wantLogins, wantAcks)
				}
			})
		}
	}
}

// An install on a CLI that holds no Wendy Cloud login used to skip enrollment
// without a word, or with --pre-enroll to name the command to type. It now
// offers the login itself, before anything is downloaded, built or written, and
// enrolls with the session that login saved. Declining installs without
// enrollment and asks nothing more.
func TestInstallEnrollmentOffersLoginWhenLoggedOut(t *testing.T) {
	resolvers := map[string]func(context.Context, *config.Config, preEnrollOptions, bool) (*config.AuthConfig, error){
		"full OS": func(ctx context.Context, cfg *config.Config, opts preEnrollOptions, interactive bool) (*config.AuthConfig, error) {
			plan, err := planACMEPreEnrollment(ctx, cfg, opts, interactive)
			if plan == nil {
				return nil, err
			}
			return plan.auth, err
		},
		"Wendy Lite": resolveLiteInstallEnrollment,
	}
	const savedCloud = "grpc.wendy.sh:443"
	yes, no := true, false
	for kind, resolve := range resolvers {
		for _, tc := range []struct {
			name        string
			opts        preEnrollOptions
			interactive bool
			login       *bool // the answer to the login question; nil when it must not be asked
			cancelled   bool  // the login question is closed with Ctrl+C
			loginErr    error // the login's failure
			ack         *bool // the answer to "Continue installing without enrollment?"; nil when it must not be asked
			wantSession bool
			wantErr     error
		}{
			{name: "logs in and enrolls", opts: preEnrollOptions{mode: preEnrollAuto}, interactive: true, login: &yes, wantSession: true},
			{name: "logs in and enrolls with --pre-enroll", opts: preEnrollOptions{mode: preEnrollForced}, interactive: true, login: &yes, wantSession: true},
			{name: "login declined", opts: preEnrollOptions{mode: preEnrollAuto}, interactive: true, login: &no},
			{name: "login question cancelled", opts: preEnrollOptions{mode: preEnrollAuto}, interactive: true, cancelled: true, wantErr: ErrUserCancelled},
			{name: "login failed and the install goes on", opts: preEnrollOptions{mode: preEnrollAuto}, interactive: true, login: &yes, loginErr: errors.New("browser login timed out"), ack: &yes},
			{name: "login failed and the install is stopped", opts: preEnrollOptions{mode: preEnrollAuto}, interactive: true, login: &yes, loginErr: errors.New("browser login timed out"), ack: &no, wantErr: ErrUserCancelled},
			{name: "no terminal", opts: preEnrollOptions{mode: preEnrollAuto}},
			{name: "--pre-enroll without a terminal", opts: preEnrollOptions{mode: preEnrollForced}, wantErr: config.ErrNotLoggedIn},
			{name: "--cloud-grpc names a session", opts: preEnrollOptions{mode: preEnrollAuto, cloudGRPC: "dev.example.com:443"}, interactive: true, login: &no},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				stubEnrollPrompts(t)
				t.Setenv("WENDY_SECRET_STORE", "file")
				setTempConfig(t, &config.Config{})
				asked := 0
				promptInstallAccess = func(bool) (string, error) {
					asked++
					if tc.cancelled {
						return "", ErrUserCancelled
					}
					if tc.login == nil {
						t.Fatal("unexpected access picker")
					}
					if *tc.login {
						return accessCloud, nil
					}
					return accessOpen, nil
				}
				confirmInstallLogin = func() (bool, error) {
					asked++
					if tc.cancelled {
						return false, ErrUserCancelled
					}
					if tc.login == nil {
						t.Fatal("unexpected login question")
					}
					return *tc.login, nil
				}
				logins := 0
				stubEnrollmentLogin(t, func(_ context.Context, opts oidcLoginOptions) error {
					logins++
					if opts.CloudGRPC != defaultProdCloudGRPC {
						t.Errorf("login went to %q, want the production Cloud", opts.CloudGRPC)
					}
					if tc.loginErr != nil {
						return tc.loginErr
					}
					saved := *oidcEnrollmentAuth(t)
					saved.CloudGRPC = savedCloud
					return config.Save(&config.Config{Auth: []config.AuthConfig{saved}})
				})
				acks := 0
				confirmContinueUnenrolled = func() (bool, error) {
					acks++
					if tc.ack == nil {
						t.Fatal("unexpected continue-unenrolled question")
					}
					return *tc.ack, nil
				}
				names := 0
				promptDeviceName = func(string, string, tui.ValidateFunc) (string, error) {
					names++
					return "lab-box", nil
				}

				got, err := resolve(context.Background(), &config.Config{}, tc.opts, tc.interactive)

				if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
					t.Fatalf("error = %v, want %v", err, tc.wantErr)
				}
				if tc.wantSession {
					if got == nil || got.CloudGRPC != savedCloud {
						t.Fatalf("session = %v, want the one the login saved", got)
					}
				} else if got != nil {
					t.Fatalf("session = %v, want an install without enrollment", got)
				}
				wantAsked, wantLogins, wantAcks := 0, 0, 0
				if tc.login != nil || tc.cancelled {
					wantAsked = 1
				}
				if tc.login != nil && *tc.login {
					wantLogins = 1
				}
				if tc.ack != nil {
					wantAcks = 1
				}
				if asked != wantAsked || logins != wantLogins || acks != wantAcks {
					t.Fatalf("login questions = %d, logins = %d, continue-unenrolled questions = %d; want %d, %d and %d", asked, logins, acks, wantAsked, wantLogins, wantAcks)
				}
				if !tc.wantSession && names != 0 {
					t.Fatal("asked for a device name to enroll with no session to enroll")
				}
				if tc.name == "--pre-enroll without a terminal" && !strings.Contains(err.Error(), "--pre-enroll:") {
					t.Fatalf("error = %v, want it to name --pre-enroll", err)
				}
			})
		}
	}
}

// saveOneSession makes one signed-in Cloud session the install can enroll with.
func saveOneSession(t *testing.T) {
	t.Helper()
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	if err := config.Save(&config.Config{Auth: []config.AuthConfig{{CloudGRPC: "prod.example.com:443", Certificates: []config.CertificateInfo{{OrganizationID: 7, PemCertificate: testCertPEM(t, time.Now().Add(24*time.Hour))}}}}}); err != nil {
		t.Fatal(err)
	}
}

func TestInstallAccessItems(t *testing.T) {
	for _, tc := range []struct {
		privateSupported bool
		want             []string
	}{
		{true, []string{accessCloud, accessPrivate, accessOpen}},
		{false, []string{accessCloud, accessOpen}},
	} {
		var names []string
		for _, item := range installAccessItems(tc.privateSupported) {
			names = append(names, item.Name)
			if item.Value != item.Name || item.Description == "" {
				t.Errorf("incomplete access option %+v", item)
			}
		}
		if !slices.Equal(names, tc.want) {
			t.Errorf("private supported = %v: got %v, want %v", tc.privateSupported, names, tc.want)
		}
	}
}

func TestRecoveryPrivateOwnershipUsesPromptedName(t *testing.T) {
	stubEnrollPrompts(t)
	setInteractive(t, true)
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	promptInstallAccess = func(privateSupported bool) (string, error) {
		if !privateSupported {
			t.Fatal("missing private ownership option")
		}
		return accessPrivate, nil
	}
	promptDeviceName = func(_, _ string, validate tui.ValidateFunc) (string, error) {
		if validate("") == nil {
			t.Fatal("private install accepts an empty name")
		}
		return "lab-box", nil
	}
	opts := preEnrollOptions{}
	name, cloud, err := settleRecoveryFirstBoot(context.Background(), recoveryTestConfirm, nil, false, "", &opts, true)
	if err != nil || len(cloud) != 0 || name != "lab-box" || opts.closedDeviceName != name || len(opts.ownerKeys) == 0 {
		t.Fatalf("name=%q, verify=%q, cloud=%t, owner key=%t, err=%v", name, opts.closedDeviceName, len(cloud) > 0, len(opts.ownerKeys) > 0, err)
	}
}

func TestFirstBootChoicesAskEnrollBeforeName(t *testing.T) {
	stubEnrollPrompts(t)
	saveOneSession(t)
	setInteractive(t, true)
	var events []string
	promptInstallAccess = func(bool) (string, error) { events = append(events, "enroll"); return accessCloud, nil }
	promptDeviceName = func(string, string, tui.ValidateFunc) (string, error) {
		events = append(events, "name")
		return "lab-box", nil
	}
	name, plan, err := resolveFirstBootChoices(context.Background(), "", preEnrollOptions{mode: preEnrollAuto})
	if err != nil || name != "lab-box" || plan == nil || strings.Join(events, ",") != "enroll,name" {
		t.Fatalf("name %q, plan %v, err %v, events %v; want enroll asked before name", name, plan, err, events)
	}
}

func TestInstallNamePromptRejectsTakenName(t *testing.T) {
	stubEnrollPrompts(t)
	stubOrgDeviceNames(t, []string{"brave-dolphin"}, nil)
	setInteractive(t, true)
	promptDeviceName = func(_, _ string, validate tui.ValidateFunc) (string, error) {
		err := validate("brave-dolphin")
		if want := "Another device in your organization already uses brave-dolphin. Try another name."; err == nil || err.Error() != want {
			t.Fatalf("validate(taken) = %v; want %q", err, want)
		}
		var hinted interface{ Hint() string }
		if !errors.As(err, &hinted) || hinted.Hint() != takenNameHint("brave-dolphin") {
			t.Fatalf("validate(taken) = %v; want the old-entry hint under the error", err)
		}
		if err := validate("otter-one"); err != nil {
			t.Fatalf("validate(free) = %v", err)
		}
		return "otter-one", nil
	}
	name, err := resolveInstallDeviceName(context.Background(), "", &config.AuthConfig{}, true)
	if err != nil || name != "otter-one" {
		t.Fatalf("name %q, err %v", name, err)
	}
}

func TestInstallTakenFlagNameFailsWithoutTerminal(t *testing.T) {
	stubEnrollPrompts(t) // the reservation fails the test if reached
	saveOneSession(t)
	config.SetOrganizationName("prod.example.com:443", "7", "Wendy Labs, Inc.")
	stubOrgDeviceNames(t, []string{"brave-dolphin"}, nil)
	setInteractive(t, false)
	name := "brave-dolphin"
	_, err := resolveProvisioningJSON(context.Background(), preEnrollOptions{mode: preEnrollForced, cloudGRPC: "prod.example.com:443"}, &name)
	want := "Another device in Wendy Labs, Inc. already uses brave-dolphin. Pass a different --device-name.\n  If that is this device's old entry, remove it with: wendy cloud device unenroll --device brave-dolphin"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v; want %q", err, want)
	}
}

func TestInstallTakenFlagNameAsksWithSuggestion(t *testing.T) {
	stubEnrollPrompts(t)
	stubOrgDeviceNames(t, []string{"brave-dolphin", "brave-dolphin-2"}, nil)
	setInteractive(t, true)
	promptDeviceNameDefault = func(_, _, def string, _ tui.ValidateFunc) (string, error) {
		if def != "brave-dolphin-3" {
			t.Fatalf("suggested %q; want brave-dolphin-3", def)
		}
		return def, nil
	}
	var name string
	var err error
	out := captureStdout(t, func() {
		name, err = resolveInstallDeviceName(context.Background(), "brave-dolphin", &config.AuthConfig{}, true)
	})
	if err != nil || name != "brave-dolphin-3" || !strings.Contains(out, "Another device in your organization already uses brave-dolphin.") {
		t.Fatalf("name %q, err %v, output %q", name, err, out)
	}
}

func TestInstallNameCheckLookupFailureCarriesOn(t *testing.T) {
	stubEnrollPrompts(t)
	stubOrgDeviceNames(t, nil, errors.New("issuer not found"))
	setInteractive(t, false)
	name, err := resolveInstallDeviceName(context.Background(), "brave-dolphin", &config.AuthConfig{}, true)
	if err != nil || name != "brave-dolphin" {
		t.Fatalf("name %q, err %v; want the flag name kept when Cloud can't be asked", name, err)
	}
}

func TestInstallNameNotCheckedWithoutEnrollment(t *testing.T) {
	stubEnrollPrompts(t)
	calls := stubOrgDeviceNames(t, []string{"brave-dolphin"}, nil)
	setInteractive(t, false)
	name, err := resolveInstallDeviceName(context.Background(), "brave-dolphin", nil, true)
	if err != nil || name != "brave-dolphin" || *calls != 0 {
		t.Fatalf("name %q, err %v, lookups %d; want no Cloud check without enrollment", name, err, *calls)
	}
}
