package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

type stagingHarness struct {
	client   agentpb.WendyAgentServiceClient
	reboots  chan struct{}
	stateDir string
	// serverCtx is the UpdateOS stream's context as the server sees it.
	serverCtx chan context.Context
}

func startStagingHarness(t *testing.T, stager DriverSlotStager, order *[]string) *stagingHarness {
	t.Helper()
	h := &stagingHarness{reboots: make(chan struct{}, 1), stateDir: t.TempDir(), serverCtx: make(chan context.Context, 1)}
	orig := systemctlFn
	systemctlFn = func(context.Context, ...string) ([]byte, error) { return nil, nil }
	install := func(ctx context.Context, onProgress func(string, int32)) error {
		*order = append(*order, "install")
		h.serverCtx <- ctx
		onProgress("done", 100)
		return nil
	}
	client, cleanup := startAgentServer(t, &mockNetworkManager{}, &mockHardwareDiscoverer{}, &mockBluetoothManager{}, func(svc *AgentService) {
		svc.isWendyOSHost = func() bool { return true }
		svc.osUpdateStateDir = h.stateDir
		svc.osUpdateAckWait = 100 * time.Millisecond
		svc.selectOSUpdater = func(string, string) (osUpdater, error) {
			return scriptedUpdater{fakeUpdater: fakeUpdater{nameVal: updaterNameWendyOS}, fn: install}, nil
		}
		svc.osUpdateReboot = func(string) error { h.reboots <- struct{}{}; return nil }
		svc.SetDriverStager(stager)
	})
	t.Cleanup(func() {
		cleanup()
		systemctlFn = orig
	})
	h.client = client
	return h
}

type refusingStager struct{}

func (refusingStager) beginDriverUpdate(context.Context, string, func(string)) (driverGate, func(), error) {
	return func(context.Context, string) error { return errors.New("missing driver") }, func() {}, nil
}

func TestUpdateOSDriverRefusal(t *testing.T) {
	for _, allow := range []bool{false, true} {
		var order []string
		h := startStagingHarness(t, refusingStager{}, &order)
		stream, err := h.client.UpdateOS(testCtx(t), &agentpb.UpdateOSRequest{ArtifactUrl: "https://example.invalid/os.wendy", AllowDriverLoss: allow})
		if err != nil {
			t.Fatal(err)
		}
		for {
			r, err := stream.Recv()
			if err != nil {
				t.Fatal(err)
			}
			if r.GetFailed() != nil {
				if allow || !strings.Contains(r.GetFailed().GetErrorMessage(), "missing driver") {
					t.Fatal(r)
				}
				break
			}
			if r.GetCompleted() != nil {
				if !allow {
					t.Fatal(r)
				}
				break
			}
		}
		if allow {
			select {
			case <-h.reboots:
			case <-time.After(time.Second):
				t.Fatal("no reboot")
			}
		} else if osUpdateStagedThisBoot(h.stateDir) || len(h.reboots) > 0 {
			t.Fatal("refusal left a pending boot")
		}
	}
}
func TestUpdateOSV2DriverRefusal(t *testing.T) {
	orig := systemctlFn
	systemctlFn = func(context.Context, ...string) ([]byte, error) { return nil, nil }
	defer func() { systemctlFn = orig }()
	svc := NewOSUpdateService(zap.NewNop(), &AgentInstaller{})
	svc.isWendyOSHost = func() bool { return true }
	svc.stateDir = t.TempDir()
	svc.selectUpdater = func(string, string) (osUpdater, error) {
		return scriptedUpdater{fakeUpdater: fakeUpdater{nameVal: updaterNameWendyOS}, fn: installsCleanly}, nil
	}
	svc.SetDriverStager(refusingStager{})
	stream := &osUpdateV2Stream{ctx: context.Background()}
	if err := svc.UpdateOS(&agentpbv2.UpdateOSRequest{ArtifactUrl: "https://example.invalid/os.wendy"}, stream); err != nil {
		t.Fatal(err)
	}
	if stream.sent[len(stream.sent)-1].GetFailed() == nil || osUpdateStagedThisBoot(svc.stateDir) {
		t.Fatal(stream.sent)
	}
}

func TestDriverGateSubprocess(t *testing.T) {
	for _, accept := range []bool{true, false} {
		bin := filepath.Join(t.TempDir(), "updater")
		if err := os.WriteFile(bin, []byte(`#!/bin/sh
test "$3" = --driver-gate || exit 2
echo '{"driver_gate":"/test-root"}'
test "$(head -c 1)" = Y || exit 1
echo '{"phase":"done","percent":100}'
`), 0755); err != nil {
			t.Fatal(err)
		}
		gate := func(_ context.Context, root string) error {
			if root != "/test-root" || !accept {
				return errors.New("driver unavailable")
			}
			return nil
		}
		_, err := newWendyOSUpdater(zap.NewNop()).runInstall(context.Background(), bin, "file", gate, func(string, int32) {})
		if (err == nil) != accept || (!accept && !strings.Contains(err.Error(), "driver unavailable")) {
			t.Errorf("accept=%v err=%v", accept, err)
		}
	}
}

// A cancelled update must let the updater unmount the slot before it exits.
func TestCancelledDriverGateLetsUpdaterCleanUp(t *testing.T) {
	dir := t.TempDir()
	bin, cleaned := filepath.Join(dir, "updater"), filepath.Join(dir, "cleaned")
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
trap 'sleep 0.2; touch "`+cleaned+`"; exit 1' TERM
echo '{"driver_gate":"/test-root"}'
while :; do sleep 0.05; done
`), 0755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gate := func(ctx context.Context, _ string) error {
		cancel()
		return ctx.Err()
	}
	if _, err := newWendyOSUpdater(zap.NewNop()).runInstall(ctx, bin, "file", gate, func(string, int32) {}); err == nil {
		t.Fatal("cancelled update succeeded")
	}
	if !fileExists(cleaned) {
		t.Fatal("updater was killed before it could clean up")
	}
}

// Outside the gate a cancelled updater must not live on to switch the boot slot.
func TestCancelledInstallNeverSwitchesSlot(t *testing.T) {
	for _, gated := range []bool{false, true} {
		t.Run(map[bool]string{false: "ungated", true: "after approval"}[gated], func(t *testing.T) {
			dir := t.TempDir()
			bin, swapped := filepath.Join(dir, "updater"), filepath.Join(dir, "swapped")
			script := "#!/bin/sh\ntrap : TERM\n"
			var gate driverGate
			if gated {
				script += `echo '{"driver_gate":"/test-root"}'; test "$(head -c 1)" = Y || exit 1` + "\n"
				gate = func(context.Context, string) error { return nil }
			}
			script += `echo '{"phase":"verify","percent":-1}'; sleep 0.3; sleep 0.3; touch "` + swapped + `"` + "\n"
			if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, err := newWendyOSUpdater(zap.NewNop()).runInstall(ctx, bin, "file", gate, func(phase string, _ int32) {
				if phase == "verify" {
					cancel()
				}
			})
			if err == nil {
				t.Fatal("cancelled update succeeded")
			}
			// Outlive the script, which would otherwise switch after we look.
			time.Sleep(time.Second)
			if fileExists(swapped) {
				t.Fatal("slot switched after the update was reported as failed")
			}
		})
	}
}

func TestDriverGateInstallCompatibility(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		t.Run(map[bool]string{true: "legacy", false: "approval required"}[legacy], func(t *testing.T) {
			s, _, _ := newStagingDriverService(t, testKernel)
			// An advertised gate that fails must never trigger a legacy retry.
			s.supportsDriverGate = updaterSupportsDriverGate
			extra := ""
			if !legacy {
				extra = `,"capabilities":{"driver_gate":true}`
			}
			trace := stubWendyOSPreflightBinary(t, `
if [ "$1" = check ]; then
  test "$2" = --json
  echo '{"ok":true,"checks":[{"name":"no update pending","ok":true}]`+extra+`}'
  exit 0
fi
if [ "$#" = 3 ] && [ "$3" = --driver-gate ]; then
  echo gated >> "$WENDY_TEST_UPDATE_TRACE"
  exit 1
fi
test "$#" = 2
`)
			installRunning(t, s, "wendyos-hello", driverImage(t, "a"))
			const url = "https://example.invalid/os.wendy"
			ctx := context.Background()
			gate, release, err := s.beginDriverUpdate(ctx, url, func(string) {})
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			w := newWendyOSUpdater(zap.NewNop())
			w.prepareRootfs = func(context.Context) error { return nil }
			err = w.install(ctx, url, gate, func(string, int32) {})
			if (err == nil) != legacy {
				t.Fatalf("legacy=%v: %v", legacy, err)
			}
			want := "check\ninstall\n"
			if !legacy {
				want += "gated\n"
			}
			assertWendyOSPreflightCalls(t, trace, want)
		})
	}
}

func TestDriverGateCapabilityProbe(t *testing.T) {
	const ready = `{"ok":true,"checks":[{"name":"no update pending","ok":true}]`
	const pending = `{"ok":false,"checks":[{"name":"no update pending","ok":false}]`
	const enabled = `,"capabilities":{"driver_gate":true}}`
	for _, tc := range []struct {
		name, output string
		exit         int
		want, fail   bool
	}{
		{"ready", ready + enabled, 0, true, false},
		{"pending", pending + enabled, 5, true, false},
		{"legacy pending", pending + "}", 5, false, false},
		{"unknown capability", ready + `,"capabilities":{"future":true}}`, 0, false, false},
		{"disabled", ready + `,"capabilities":{"driver_gate":false}}`, 0, false, false},
		{"null", ready + `,"capabilities":null}`, 0, false, true},
		{"string", ready + `,"capabilities":{"driver_gate":"false"}}`, 0, false, true},
		{"duplicate", ready + `,"capabilities":{"driver_gate":true,"driver_gate":false}}`, 0, false, true},
		{"malformed", "{", 0, false, true},
		{"broken command", "", 1, false, true},
		{"wrong exit", ready + "}", 5, false, true},
		{"old usage", "usage:\n  wendyos-update install <url|path>   install a .wendy artifact (no reboot)", 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			redirect := ""
			if tc.exit == 1 {
				redirect = " >&2"
			}
			stubWendyOSPreflightBinary(t, fmt.Sprintf("echo '%s'%s\nexit %d\n", tc.output, redirect, tc.exit))
			got, err := updaterSupportsDriverGate(context.Background())
			if got != tc.want || (err != nil) != tc.fail {
				t.Fatalf("supported=%v err=%v", got, err)
			}
		})
	}
}
