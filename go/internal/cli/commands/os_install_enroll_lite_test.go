//go:build darwin || linux || windows

package commands

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/serialsession"
)

func TestLiteInstallEnrollmentSelectsSessionWithoutLegacyRPCs(t *testing.T) {
	stubEnrollPrompts(t)
	resolveOrgFn = func(context.Context, *config.AuthConfig, bool) (OrgResolution, error) {
		t.Fatal("Lite install must not call the retired v1 organization API")
		return OrgResolution{}, nil
	}
	auth := oidcEnrollmentAuth(t)
	auth.CloudGRPC = "grpc.wendy.sh:443"
	cfg := &config.Config{Auth: []config.AuthConfig{*auth}}
	for _, mode := range []preEnrollMode{preEnrollAuto, preEnrollForced} {
		promptInstallAccess = func(bool) (string, error) { return accessCloud, nil }
		got, err := resolveLiteInstallEnrollment(context.Background(), cfg, preEnrollOptions{mode: mode}, mode == preEnrollAuto)
		if err != nil || got == nil || got.CloudGRPC != auth.CloudGRPC {
			t.Fatalf("session = %v, error = %v", got, err)
		}
	}
}

func TestLiteInstallEnrollmentSkipAndFailures(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        preEnrollMode
		interactive bool
		confirm     bool
		ack         bool
		wantErr     string
	}{
		{name: "explicit skip", mode: preEnrollSkip, interactive: true},
		{name: "automatic noninteractive", mode: preEnrollAuto},
		{name: "declined enrollment", mode: preEnrollAuto, interactive: true},
		{name: "invalid session stops forced install", mode: preEnrollForced, wantErr: "--pre-enroll:"},
		{name: "invalid session acknowledged", mode: preEnrollAuto, interactive: true, confirm: true, ack: true},
		{name: "invalid session cancels", mode: preEnrollAuto, interactive: true, confirm: true, wantErr: ErrUserCancelled.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubEnrollPrompts(t)
			promptInstallAccess = func(bool) (string, error) {
				if tc.confirm {
					return accessCloud, nil
				}
				return accessOpen, nil
			}
			confirmContinueUnenrolled = func() (bool, error) { return tc.ack, nil }
			// A legacy session cannot supply the tenant operator identity.
			cfg := &config.Config{Auth: twoSessionConfig().Auth[:1]}
			got, err := resolveLiteInstallEnrollment(context.Background(), cfg, preEnrollOptions{mode: tc.mode}, tc.interactive)
			if got != nil {
				t.Fatal("unexpected enrollment session")
			}
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestEnrollInstalledLiteUsesLiveEnrollmentOnce(t *testing.T) {
	origWait, origEnroll := waitInstalledLiteFn, runLiteEnrollmentFn
	t.Cleanup(func() { waitInstalledLiteFn, runLiteEnrollmentFn = origWait, origEnroll })
	waitErr := errors.New("board did not boot")
	enrollErr := errors.New("asset reserved but certificate not confirmed")
	for _, tc := range []struct {
		name               string
		waitErr, enrollErr error
	}{
		{name: "success"},
		{name: "readiness failure", waitErr: waitErr},
		{name: "enrollment failure", enrollErr: enrollErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(context.Background(), struct{}{}, "install")
			auth := &config.AuthConfig{CloudGRPC: "grpc.wendy.sh:443"}
			original := discovery.SerialPortInfo{Port: "/dev/original"}
			calls := 0
			waitInstalledLiteFn = func(gotCtx context.Context, port discovery.SerialPortInfo, interactive bool) (discovery.SerialPortInfo, error) {
				if gotCtx != ctx || port != original || !interactive {
					t.Fatal("readiness target changed")
				}
				return discovery.SerialPortInfo{Port: "/dev/confirmed-after-reboot"}, tc.waitErr
			}
			runLiteEnrollmentFn = func(cmd *cobra.Command, target models.ExternalDevice, gotAuth *config.AuthConfig, name string, opts liteEnrollmentOptions) error {
				calls++
				if cmd.Context() != ctx || gotAuth != auth || name != "camera" || opts.brokerPort != 5055 {
					t.Fatal("live enrollment lost install options")
				}
				if target.ProviderKey != "wendy-lite" || target.ConnectionType() != "USB" || target.ConnectionInfo["serialPort"] != "/dev/confirmed-after-reboot" || target.OSVersion != "0.11.0" {
					t.Fatalf("wrong enrollment target: %+v", target)
				}
				return tc.enrollErr
			}
			err := enrollInstalledLite(ctx, original, auth, "camera", "0.11.0", true)
			wantCalls := 1
			if tc.waitErr != nil {
				wantCalls = 0
			}
			if calls != wantCalls {
				t.Fatalf("enrollment calls = %d, want %d", calls, wantCalls)
			}
			wantErr := tc.waitErr
			if wantErr == nil {
				wantErr = tc.enrollErr
			}
			if wantErr == nil {
				if err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, wantErr) || !strings.Contains(err.Error(), "firmware was flashed") || !strings.Contains(err.Error(), "without reflashing") {
				t.Fatalf("missing partial-success or recovery guidance: %v", err)
			}
		})
	}
}

func TestWaitInstalledLiteDoesNotSwitchDevices(t *testing.T) {
	origProbe, origPorts, origTimeout := probeInstalledLiteFn, installedLitePortsFn, installedLiteBootTimeout
	t.Cleanup(func() {
		probeInstalledLiteFn, installedLitePortsFn, installedLiteBootTimeout = origProbe, origPorts, origTimeout
	})
	installedLiteBootTimeout = 5 * time.Millisecond
	original := discovery.SerialPortInfo{Port: "/dev/original"}
	for _, tc := range []struct {
		name                  string
		ready, canceled, uart bool
		wantErr               string
	}{
		{name: "ready", ready: true},
		{name: "renamed port needs selection", wantErr: "changed after reboot"},
		{name: "cancel", canceled: true, wantErr: "context canceled"},
		{name: "UART cannot enroll", uart: true, wantErr: "native USB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probeInstalledLiteFn = func(ctx context.Context, port string) error {
				if tc.canceled || tc.uart {
					t.Fatal("unexpected probe")
				}
				if port != original.Port {
					t.Fatalf("probed another board: %s", port)
				}
				if tc.ready {
					return nil
				}
				return errors.New("port gone")
			}
			installedLitePortsFn = func() ([]discovery.SerialPortInfo, error) {
				return []discovery.SerialPortInfo{{Port: "/dev/another-board"}}, nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			port := original
			if tc.uart {
				port.Transport = discovery.SerialTransportUARTBridge
			}
			got, err := waitInstalledLite(ctx, port, false)
			if tc.wantErr == "" {
				if err != nil || got != original {
					t.Fatalf("got %+v, %v", got, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) || got.Port != "" {
				t.Fatalf("got %+v, %v; want %q", got, err, tc.wantErr)
			}
		})
	}
}

// Firmware without cloud enrollment is not fixed by rebuilding or re-enrolling:
// the message says the board works, is not enrolled, and to install another image.
func TestEnrollInstalledLiteNoCloudEnrollmentSaysToChooseAnotherImage(t *testing.T) {
	origWait, origEnroll := waitInstalledLiteFn, runLiteEnrollmentFn
	t.Cleanup(func() { waitInstalledLiteFn, runLiteEnrollmentFn = origWait, origEnroll })
	waitInstalledLiteFn = func(_ context.Context, port discovery.SerialPortInfo, _ bool) (discovery.SerialPortInfo, error) {
		return port, nil
	}
	runLiteEnrollmentFn = func(*cobra.Command, models.ExternalDevice, *config.AuthConfig, string, liteEnrollmentOptions) error {
		return errLiteNoCloudEnrollment
	}
	err := enrollInstalledLite(context.Background(), discovery.SerialPortInfo{Port: "/dev/x"}, &config.AuthConfig{CloudGRPC: "g:443"}, "n", "v", true)
	if err == nil {
		t.Fatal("want an error")
	}
	for _, bad := range []string{"rebuild", "wendy device enroll"} {
		if strings.Contains(err.Error(), bad) {
			t.Fatalf("message contains %q: %v", bad, err)
		}
	}
	for _, want := range []string{"flashed", "not enrolled", "Install again and choose", wendyLiteCloudImage} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("message lacks %q: %v", want, err)
		}
	}
}

// The catalog's cloud_enrollment value decides the pre-flash refusal: no
// stops the install and names a same-chip image that has it; yes and a
// catalog that says nothing (an older one) both let the install go on.
func TestCheckCatalogImageCanEnrollFollowsCatalogValue(t *testing.T) {
	yes, no := true, false
	boards := func(net, native *bool) []wendyLiteCatalogBoard {
		return []wendyLiteCatalogBoard{
			{Name: "c6_net", DisplayName: "C6 net", Target: "esp32c6", CloudEnrollment: net},
			{Name: "c6_native", DisplayName: "C6 native", Target: "esp32c6", CloudEnrollment: native},
			{Name: "s3", DisplayName: "S3", Target: "esp32s3", CloudEnrollment: &no},
		}
	}
	if err := checkCatalogImageCanEnroll(boards(&yes, &yes), "c6_net"); err != nil {
		t.Fatalf("catalog says yes: %v", err)
	}
	if err := checkCatalogImageCanEnroll(boards(nil, nil), "c6_net"); err != nil {
		t.Fatalf("catalog says nothing: %v", err)
	}
	err := checkCatalogImageCanEnroll(boards(&no, &yes), "c6_net")
	if err == nil || !strings.Contains(err.Error(), "Nothing was flashed") || !strings.Contains(err.Error(), `"C6 native"`) {
		t.Fatalf("catalog says no: got %v; want a stop naming the same-chip image", err)
	}
	err = checkCatalogImageCanEnroll(boards(&no, &no), "s3")
	if err == nil || !strings.Contains(err.Error(), "Nothing was flashed") || strings.Contains(err.Error(), `"`) {
		t.Fatalf("no image with enrollment for the chip: got %v; want a stop naming none", err)
	}
}

func TestLiteCloudEnrollmentLabelFollowsCatalogValue(t *testing.T) {
	yes, no := true, false
	if got := liteCloudEnrollmentLabel(&yes); !strings.Contains(got, "yes") {
		t.Fatalf("yes: %q", got)
	}
	if got := liteCloudEnrollmentLabel(&no); !strings.Contains(got, "no") {
		t.Fatalf("no: %q", got)
	}
	if got := liteCloudEnrollmentLabel(nil); got != "" {
		t.Fatalf("nothing: %q", got)
	}
}

func TestLiteInstallChecksGivenNameBeforeFlashing(t *testing.T) {
	stubSessionTerminals(t, false, false, nil)
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	t.Setenv("WENDY_SECRET_STORE", "file")
	auth := oidcEnrollmentAuth(t)
	auth.CloudGRPC = "prod.example.com:443"
	if err := config.Save(&config.Config{Auth: []config.AuthConfig{*auth}}); err != nil {
		t.Fatal(err)
	}
	stubOrgDeviceNames(t, []string{"brave-dolphin"}, nil)
	err := installESP32Firmware(context.Background(), false, "", "esp32c6_generic_native",
		serialsession.Resolve("/dev/ttyACM0"), wifiCLIOptions{NoWifi: true}, "brave-dolphin",
		preEnrollOptions{mode: preEnrollForced, cloudGRPC: "prod.example.com:443"})
	want := "Another device in your organization already uses brave-dolphin. Pass a different --device-name.\n  If that is this device's old entry, remove it with: wendy cloud device unenroll --device brave-dolphin"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v; want %q before anything is flashed", err, want)
	}
}

// Stopping at the name question after the flash leaves the board unenrolled;
// the person must still learn how to finish.
func TestEnrollInstalledLiteCancelSaysHowToFinish(t *testing.T) {
	origWait, origRun := waitInstalledLiteFn, runLiteEnrollmentFn
	t.Cleanup(func() { waitInstalledLiteFn, runLiteEnrollmentFn = origWait, origRun })
	waitInstalledLiteFn = func(_ context.Context, p discovery.SerialPortInfo, _ bool) (discovery.SerialPortInfo, error) {
		return p, nil
	}
	runLiteEnrollmentFn = func(*cobra.Command, models.ExternalDevice, *config.AuthConfig, string, liteEnrollmentOptions) error {
		return ErrUserCancelled
	}
	var err error
	captureStdout(t, func() {
		err = enrollInstalledLite(context.Background(), discovery.SerialPortInfo{Port: "/dev/ttyACM0"}, &config.AuthConfig{CloudGRPC: "prod.example.com:443"}, "lab", "1.4.0", true)
	})
	if err == nil || errors.Is(err, ErrUserCancelled) || !strings.Contains(err.Error(), "not enrolled") ||
		!strings.Contains(err.Error(), "wendy device enroll --cloud-grpc prod.example.com:443") {
		t.Fatalf("got %v; want a visible error saying how to finish enrollment", err)
	}
}
