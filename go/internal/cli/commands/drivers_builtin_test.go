package commands

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestBuiltinState(t *testing.T) {
	be := func(enabled, hardware, active, overridden bool) *agentpbv2.BuiltinDriver {
		return &agentpbv2.BuiltinDriver{Name: "intel-be202", Enabled: enabled, HardwarePresent: hardware, Active: active, Overridden: overridden}
	}
	for _, tc := range []struct {
		name string
		b    *agentpbv2.BuiltinDriver
		want string
	}{
		{"off beats everything", be(false, true, true, true), "off"},
		{"overridden", be(true, true, false, true), "overridden"},
		{"overridden without hardware", be(true, false, false, true), "overridden"},
		{"no card", be(true, false, false, false), "no card"},
		{"active", be(true, true, true, false), "active"},
		{"inactive", be(true, true, false, false), "inactive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := builtinState(tc.b); got != tc.want {
				t.Errorf("state = %q, want %q", got, tc.want)
			}
		})
	}
}

// The agent knows which /data copy shadows the bundled one; a copy the CLI sees
// without a kernel (unreadable, in another bucket) is not proof of an override.
func TestBuiltinStateUsesAgentOverride(t *testing.T) {
	b := &agentpbv2.BuiltinDriver{Name: "intel-be202", Enabled: true, HardwarePresent: true, Active: true}
	if got := builtinState(b); got != "active" {
		t.Errorf("not overridden by the agent: state = %q, want active", got)
	}
	b = &agentpbv2.BuiltinDriver{Name: "intel-be202", Enabled: true, HardwarePresent: true, Overridden: true}
	if got := builtinState(b); got != "overridden" {
		t.Errorf("overridden by the agent: state = %q, want overridden", got)
	}
}

func TestRenderDriversListShowsBuiltin(t *testing.T) {
	resp := &agentpbv2.ListDriversResponse{
		BaseVersion:   "0.20.0",
		KernelVersion: "6.1.0",
		BuiltinDrivers: []*agentpbv2.BuiltinDriver{
			{Name: "intel-be202", Version: "2026.10.26", KernelVersion: "6.1.0", Enabled: true},
		},
	}
	orig := jsonOutput
	t.Cleanup(func() { jsonOutput = orig })

	jsonOutput = true
	out := captureStdout(t, func() {
		if err := renderDriversList(resp); err != nil {
			t.Fatal(err)
		}
	})
	t.Logf("json:\n%s", out)
	var got struct {
		BuiltIn []struct {
			Name, Version, KernelVersion, State string
		} `json:"builtIn"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.BuiltIn) != 1 || got.BuiltIn[0].State != "no_card" || got.BuiltIn[0].Name != "intel-be202" {
		t.Fatalf("builtIn = %+v", got.BuiltIn)
	}

	jsonOutput = false
	out = captureStdout(t, func() {
		if err := renderDriversList(resp); err != nil {
			t.Fatal(err)
		}
	})
	t.Logf("table:\n%s", out)
	if !strings.Contains(out, "intel-be202") || !strings.Contains(out, "no card") {
		t.Fatalf("table lacks the bundled driver: %q", out)
	}
}

func builtinTarget(t *testing.T, client fakeDriverClient, builtin bool, installed ...*agentpbv2.InstalledDriver) {
	t.Helper()
	list := &agentpbv2.ListDriversResponse{Installed: installed, BaseVersion: "0.20.0", KernelVersion: "6.1.0"}
	if builtin {
		list.BuiltinDrivers = []*agentpbv2.BuiltinDriver{{Name: "intel-be202", Enabled: false}}
	}
	client.list = list
	orig := resolveDriversTargetFn
	resolveDriversTargetFn = func(context.Context, ...resolveOption) (*SelectedDevice, error) {
		return &SelectedDevice{Agent: &grpcclient.AgentConnection{
			Host: "192.168.1.5",
			AgentService: &driverUploadAgent{version: &agentpb.GetAgentVersionResponse{
				DeviceType:        proto.String("raspberry-pi-5"),
				NetworkInterfaces: []*agentpb.NetworkInterface{{IpAddresses: []string{"192.168.1.5"}}},
			}},
			DriverService: client,
		}}, nil
	}
	t.Cleanup(func() { resolveDriversTargetFn = orig })
}

func runDriversInstall(args ...string) error {
	cmd := newDriversCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(append([]string{"install", "intel-be202"}, args...))
	return cmd.Execute()
}

func stubCatalog(t *testing.T, called *int) {
	t.Helper()
	orig := driverExtensionsForChannelFn
	driverExtensionsForChannelFn = func(context.Context, string, string, bool, int) ([]extensionEntry, error) {
		*called++
		return []extensionEntry{{Name: "intel-be202", Version: "1", KernelVersion: "6.1.0", Path: "x.raw"}}, nil
	}
	t.Cleanup(func() { driverExtensionsForChannelFn = orig })
}

func TestDriversInstallEnablesBuiltinWithoutDownload(t *testing.T) {
	var enables []string
	var installs []*fakeInstallStream
	builtinTarget(t, fakeDriverClient{enables: &enables, installs: &installs}, true)
	catalog := 0
	stubCatalog(t, &catalog)

	if err := runDriversInstall(); err != nil {
		t.Fatal(err)
	}
	if len(enables) != 1 || enables[0] != "intel-be202" {
		t.Fatalf("enables = %v", enables)
	}
	if catalog != 0 || len(installs) != 0 {
		t.Fatalf("enabling downloaded: catalog=%d installs=%d", catalog, len(installs))
	}
}

func TestDriversInstallFallsBackWhenEnableUnimplemented(t *testing.T) {
	var enables []string
	var installs []*fakeInstallStream
	builtinTarget(t, fakeDriverClient{
		enables: &enables, installs: &installs,
		enableErr: status.Error(codes.Unimplemented, ""),
	}, true)
	catalog := 0
	stubCatalog(t, &catalog)

	if err := runDriversInstall(); err != nil {
		t.Fatal(err)
	}
	if len(enables) != 1 || catalog != 1 || len(installs) != 1 {
		t.Fatalf("enables=%v catalog=%d installs=%d, want a download install", enables, catalog, len(installs))
	}
}

func TestDriversInstallNightlyDownloadsEvenWithBuiltin(t *testing.T) {
	var enables []string
	var installs []*fakeInstallStream
	builtinTarget(t, fakeDriverClient{enables: &enables, installs: &installs}, true)
	catalog := 0
	stubCatalog(t, &catalog)

	if err := runDriversInstall("--nightly"); err != nil {
		t.Fatal(err)
	}
	if len(enables) != 0 || catalog != 1 || len(installs) != 1 {
		t.Fatalf("enables=%v catalog=%d installs=%d, want a download only", enables, catalog, len(installs))
	}
}

func TestDriversInstallSurfacesEnableFailure(t *testing.T) {
	var enables []string
	var installs []*fakeInstallStream
	builtinTarget(t, fakeDriverClient{
		enables: &enables, installs: &installs,
		enableErr: status.Error(codes.Internal, "boom"),
	}, true)
	catalog := 0
	stubCatalog(t, &catalog)

	if err := runDriversInstall(); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v, want the enable failure", err)
	}
	if catalog != 0 || len(installs) != 0 {
		t.Fatalf("a failed enable fell back to a download: catalog=%d installs=%d", catalog, len(installs))
	}
}

func TestDriversInstallPRBypassesEnable(t *testing.T) {
	var enables []string
	var installs []*fakeInstallStream
	builtinTarget(t, fakeDriverClient{enables: &enables, installs: &installs}, true)
	catalog := 0
	stubCatalog(t, &catalog)

	if err := runDriversInstall("--pr", "7"); err != nil {
		t.Fatal(err)
	}
	if len(enables) != 0 || catalog != 1 {
		t.Fatalf("enables=%v catalog=%d", enables, catalog)
	}
}

func TestRenderDriversListOmitsBuiltInWhenNone(t *testing.T) {
	orig := jsonOutput
	jsonOutput = true
	t.Cleanup(func() { jsonOutput = orig })
	out := captureStdout(t, func() {
		_ = renderDriversList(&agentpbv2.ListDriversResponse{KernelVersion: "6.1.0"})
	})
	if strings.Contains(out, "builtIn") || !strings.Contains(out, `"installed": []`) {
		t.Fatalf("unexpected JSON: %s", out)
	}
}

// The stale-add-on note is about the installed table, so it stays under it.
func TestRenderDriversListStaleNoteBeforeBuiltIn(t *testing.T) {
	orig := jsonOutput
	jsonOutput = false
	t.Cleanup(func() { jsonOutput = orig })
	resp := &agentpbv2.ListDriversResponse{
		KernelVersion: "6.1.0",
		Installed:     []*agentpbv2.InstalledDriver{{Name: "acme-nic", KernelVersion: "5.0.0"}},
		BuiltinDrivers: []*agentpbv2.BuiltinDriver{
			{Name: "intel-be202", Enabled: true},
		},
	}
	out := captureStderr(t, func() {
		if err := renderDriversList(resp); err != nil {
			t.Fatal(err)
		}
	})
	note, builtIn := strings.Index(out, "not usable on this kernel"), strings.Index(out, "Built-in")
	if note < 0 || builtIn < 0 || note > builtIn {
		t.Errorf("stale note at %d, Built-in at %d, want the note first:\n%s", note, builtIn, out)
	}
}

func TestDriversInstallHelpExplainsBuiltinReenable(t *testing.T) {
	long := newDriversInstallCmd().Long
	if !strings.Contains(long, "built in") || !strings.Contains(long, "/data copy") {
		t.Errorf("install help does not explain the built-in re-enable:\n%s", long)
	}
}

func TestDriversInstallRequiresConfirmationForOverride(t *testing.T) {
	var enables []string
	builtinTarget(t, fakeDriverClient{enables: &enables}, true, &agentpbv2.InstalledDriver{Name: "intel-be202"})
	if err := runDriversInstall(); err == nil || len(enables) != 0 {
		t.Fatalf("override deleted without consent: %v", err)
	}
	if err := runDriversInstall("--force"); err != nil || len(enables) != 1 {
		t.Fatalf("explicit replacement failed: %v", err)
	}
}
