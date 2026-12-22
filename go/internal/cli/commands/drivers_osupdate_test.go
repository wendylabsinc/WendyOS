package commands

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestCountAddons(t *testing.T) {
	for n, want := range map[int]string{1: "1 driver add-on", 2: "2 driver add-ons"} {
		if got := countAddons(n); got != want {
			t.Errorf("countAddons(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestCountBuiltins(t *testing.T) {
	for n, want := range map[int]string{1: "1 built-in driver", 2: "2 built-in drivers"} {
		if got := countBuiltins(n); got != want {
			t.Errorf("countBuiltins(%d) = %q, want %q", n, got, want)
		}
	}
}

// The verdict decides whether an OS update may proceed, so each way of failing to
// stage has to reach it.
func TestDriverPreflightBlocking(t *testing.T) {
	tests := []struct {
		desc string
		pf   driverPreflight
		want bool
	}{
		{"nothing to report", driverPreflight{}, false},
		{"one add-on could not be staged", driverPreflight{
			unstaged: []unstagedAddon{{"acme-nic", "no rebuild published for 0.20.0"}},
		}, true},
		// The worst case: there may be no add-ons, or a critical one. Both look the
		// same from here, so it has to block.
		{"installed set unreadable", driverPreflight{unreadable: "context deadline exceeded"}, true},
	}
	for _, tt := range tests {
		if got := tt.pf.blocking(); got != tt.want {
			t.Errorf("%s: blocking() = %v, want %v", tt.desc, got, tt.want)
		}
	}
}

// The abort message names what the device would lose, so an operator reading a CI
// log knows which driver to go and rebuild.
func TestDriverPreflightSubject(t *testing.T) {
	got := driverPreflightSubject(driverPreflight{
		unstaged: []unstagedAddon{{"acme-nic", "x"}, {"acme-npu", "y"}},
	})
	if got != "acme-nic, acme-npu" {
		t.Errorf("subject = %q, want both names", got)
	}
	if got := driverPreflightSubject(driverPreflight{unreadable: "timeout"}); !strings.Contains(got, "could not be read") {
		t.Errorf("unreadable subject = %q, want it to say the set could not be read", got)
	}
}

// fakeDriverClient lets the pre-flight run against a driver service that fails
// the way a real one does when a device is slow or half-reachable.
type fakeDriverClient struct {
	agentpbv2.WendyDriverServiceClient
	listErr     error
	list        *agentpbv2.ListDriversResponse
	installFail string
	installs    *[]*fakeInstallStream
	enables     *[]string
	enableErr   error
}

func (f fakeDriverClient) ListDrivers(context.Context, *agentpbv2.ListDriversRequest, ...grpc.CallOption) (*agentpbv2.ListDriversResponse, error) {
	return f.list, f.listErr
}

// The case that used to be silent: a ListDrivers timeout looked exactly like a
// device with no add-ons, so the update proceeded without a word. It must now
// reach the caller as a blocking verdict.
func TestWarnDriverAddons_ListDriversFailureBlocks(t *testing.T) {
	conn := &grpcclient.AgentConnection{
		DriverService: fakeDriverClient{listErr: status.Error(codes.DeadlineExceeded, "context deadline exceeded")},
	}
	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	if !pf.blocking() {
		t.Fatal("a ListDrivers failure did not block the update")
	}
	if pf.unreadable == "" {
		t.Error("the failure was not recorded as unreadable")
	}
}

// Unimplemented does not prove the store is empty: the service is deliberately
// absent on an unenrolled connection, while unprovisioning leaves /data add-ons
// in place. An OTA must therefore require an explicit override.
func TestWarnDriverAddons_UnimplementedBlocks(t *testing.T) {
	conn := &grpcclient.AgentConnection{
		DriverService: fakeDriverClient{listErr: status.Error(codes.Unimplemented, "unknown service")},
	}
	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	if !pf.blocking() || pf.unreadable == "" {
		t.Error("an unavailable driver service did not block the update")
	}
}

func TestWarnDriverAddons_MissingClientBlocks(t *testing.T) {
	pf := warnDriverAddonsBeforeUpdate(context.Background(), &grpcclient.AgentConnection{}, "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	if !pf.blocking() || pf.unreadable == "" {
		t.Error("a connection with no driver client did not block the update")
	}
}

// A device with add-ons and no way to stage them (no manifest resolved, as with a
// local artifact) must block, naming each one.
func TestWarnDriverAddons_NoManifestBlocksPerAddon(t *testing.T) {
	conn := &grpcclient.AgentConnection{DriverService: fakeDriverClient{
		list: &agentpbv2.ListDriversResponse{
			KernelVersion: "6.18.33-v8-16k",
			Installed: []*agentpbv2.InstalledDriver{
				{Name: "acme-nic", KernelVersion: "6.18.33-v8-16k"},
				{Name: "acme-npu", KernelVersion: "6.18.33-v8-16k"},
			},
		},
	}}
	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "", "", "", 0, true, registryImageURL)
	if len(pf.unstaged) != 2 || !pf.blocking() {
		t.Fatalf("unstaged = %+v, want both add-ons blocking", pf.unstaged)
	}
	// --no-drivers is the explicit opt-out and must never block.
	if pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "", "", "", 0, false, registryImageURL); pf.blocking() {
		t.Error("--no-drivers blocked the update")
	}
}

// stubTargetRelease serves the release entry the pre-flight reads: the add-ons it
// publishes and the drivers its image bundles. It returns the read count.
func stubTargetRelease(t *testing.T, exts []extensionEntry, bundles []string, err error) *int {
	t.Helper()
	reads := 0
	orig := targetReleaseFn
	targetReleaseFn = func(context.Context, string, string, int) (deviceVersion, error) {
		reads++
		return deviceVersion{Extensions: exts, BuiltinDrivers: bundles}, err
	}
	t.Cleanup(func() { targetReleaseFn = orig })
	return &reads
}

func stubDriverExtensionsFor(t *testing.T, exts []extensionEntry, err error) {
	t.Helper()
	stubTargetRelease(t, exts, nil, err)
}

// connWithBuiltin reports one bundled copy plus any given /data add-ons.
func connWithBuiltin(c fakeDriverClient, name string, hardwarePresent bool, installed ...*agentpbv2.InstalledDriver) *grpcclient.AgentConnection {
	c.list = &agentpbv2.ListDriversResponse{
		KernelVersion: "6.18.33-v8-16k",
		Installed:     installed,
		BuiltinDrivers: []*agentpbv2.BuiltinDriver{
			{Name: name, KernelVersion: "6.18.33-v8-16k", Enabled: true, HardwarePresent: hardwarePresent, Active: hardwarePresent},
		},
	}
	return &grpcclient.AgentConnection{DriverService: c}
}

func connWithAddons(names ...string) *grpcclient.AgentConnection {
	return connWith(fakeDriverClient{}, names...)
}

func connWith(c fakeDriverClient, names ...string) *grpcclient.AgentConnection {
	installed := make([]*agentpbv2.InstalledDriver, 0, len(names))
	for _, n := range names {
		installed = append(installed, &agentpbv2.InstalledDriver{Name: n, KernelVersion: "6.18.33-v8-16k"})
	}
	c.list = &agentpbv2.ListDriversResponse{KernelVersion: "6.18.33-v8-16k", Installed: installed}
	return &grpcclient.AgentConnection{DriverService: c}
}

// If the published add-ons cannot be read, nothing can be staged — and the device
// is one reboot away from losing a driver it has. That has to block, not warn.
func TestWarnDriverAddons_ManifestFailureBlocks(t *testing.T) {
	stubDriverExtensionsFor(t, nil, errors.New("fetching manifest: 503 Service Unavailable"))

	pf := warnDriverAddonsBeforeUpdate(context.Background(), connWithAddons("acme-nic"), "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	if !pf.blocking() {
		t.Fatal("a manifest failure did not block the update")
	}
	if len(pf.unstaged) != 1 || !strings.Contains(pf.unstaged[0].reason, "503") {
		t.Errorf("unstaged = %+v, want the add-on named with the underlying cause", pf.unstaged)
	}
	// --no-drivers stays the explicit opt-out.
	if pf := warnDriverAddonsBeforeUpdate(context.Background(), connWithAddons("acme-nic"), "raspberry-pi-5", "0.20.0", "", 0, false, registryImageURL); pf.blocking() {
		t.Error("--no-drivers blocked on a manifest failure")
	}
}

// A manifest that resolves but publishes no rebuild for this add-on is the CI
// race, and looks the same to the device: it must block too.
func TestWarnDriverAddons_NoRebuildPublishedBlocks(t *testing.T) {
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "someone-else", KernelVersion: "6.19.0", Path: "p"},
	}, nil)

	pf := warnDriverAddonsBeforeUpdate(context.Background(), connWithAddons("acme-nic"), "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	if !pf.blocking() || len(pf.unstaged) != 1 {
		t.Fatalf("unstaged = %+v, want acme-nic blocking", pf.unstaged)
	}
	if !strings.Contains(pf.unstaged[0].reason, "no rebuild published") {
		t.Errorf("reason = %q, want it to say no rebuild was published", pf.unstaged[0].reason)
	}
}

// An add-on the target still publishes for the running kernel is unaffected, so
// the update must not be held up.
func TestWarnDriverAddons_UnaffectedAddonDoesNotBlock(t *testing.T) {
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "acme-nic", KernelVersion: "6.18.33-v8-16k", Path: "p"},
	}, nil)

	pf := warnDriverAddonsBeforeUpdate(context.Background(), connWithAddons("acme-nic"), "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	if pf.blocking() {
		t.Errorf("an unaffected add-on blocked the update: %+v", pf.unstaged)
	}
}

// A release that moves kernels must stage the exact matching rebuild and carry
// that kernel through to the agent, where the image itself is cross-checked.
func TestWarnDriverAddons_StagesRebuildForReleaseKernel(t *testing.T) {
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "acme-nic", KernelVersion: "6.19.0", Path: "acme-nic.raw"},
	}, nil)
	var installs []*fakeInstallStream
	conn := connWith(fakeDriverClient{installs: &installs}, "acme-nic")

	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	if pf.blocking() {
		t.Fatalf("verified rebuild blocked: %+v", pf.unstaged)
	}
	if len(installs) != 1 || len(installs[0].specs) != 1 {
		t.Fatalf("installs = %+v, want one rebuild", installs)
	}
	if got := installs[0].specs[0].GetKernelVersion(); got != "6.19.0" {
		t.Errorf("staged kernel = %q, want OTA target 6.19.0", got)
	}
}

// The new image's kernel is the one this device already runs, yet an in-use
// bundled copy is still lost when the target does not bundle it. Staged now, the
// rebuild would shadow the bundled copy if the update never lands, so the agent
// stages it after writing the slot and the CLI only checks one is published.
func TestWarnDriverAddons_InUseBuiltinOnSameKernelLeftToTheAgent(t *testing.T) {
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "intel-be202", KernelVersion: "6.18.33-v8-16k", Path: "intel-be202.raw"},
	}, nil)
	var installs []*fakeInstallStream
	conn := connWithBuiltin(fakeDriverClient{installs: &installs}, "intel-be202", true)

	var pf driverPreflight
	out := captureStderr(t, func() {
		pf = warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	})
	if pf.blocking() {
		t.Fatalf("published rebuild blocked: %+v", pf.unstaged)
	}
	if len(installs) != 0 {
		t.Fatalf("installs = %d, want nothing staged before the update", len(installs))
	}
	if !strings.Contains(out, "intel-be202: rebuild published for kernel 6.18.33-v8-16k") {
		t.Errorf("output %q does not report the published rebuild", out)
	}
}

// When the CLI serves the image itself the agent sees no registry URL and
// stages nothing, so the CLI stages the same-kernel rebuild before the update.
func TestWarnDriverAddons_ServedImageStagesInUseBuiltinOnSameKernel(t *testing.T) {
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "intel-be202", KernelVersion: "6.18.33-v8-16k", Path: "intel-be202.raw"},
	}, nil)
	var installs []*fakeInstallStream
	conn := connWithBuiltin(fakeDriverClient{installs: &installs}, "intel-be202", true)

	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", "", 0, true, localImageURL)
	if pf.blocking() {
		t.Fatalf("staged rebuild blocked: %+v", pf.unstaged)
	}
	if len(installs) != 1 || len(installs[0].specs) != 1 || !installs[0].specs[0].GetStageOnly() ||
		installs[0].specs[0].GetKernelVersion() != "6.18.33-v8-16k" {
		t.Fatalf("installs = %+v, want one stage-only rebuild for the running kernel", installs)
	}
}

// If the CLI cannot stage it, nothing will: it blocks like a /data copy.
func TestWarnDriverAddons_ServedImageUnstagedBundledCopyBlocks(t *testing.T) {
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "intel-be202", KernelVersion: "6.18.33-v8-16k", Path: "intel-be202.raw"},
	}, nil)
	conn := connWithBuiltin(fakeDriverClient{installFail: "signature verification failed"}, "intel-be202", true)

	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", "", 0, true, localImageURL)
	if !pf.blocking() || len(pf.unstaged) != 1 || pf.unstaged[0].name != "intel-be202" ||
		!strings.Contains(pf.unstaged[0].reason, "signature verification failed") {
		t.Fatalf("unstaged = %+v, want intel-be202 blocking with the agent's cause", pf.unstaged)
	}
}

// A mirror or local file resolves no manifest, so nothing can be staged: the
// bundled copy only gets the warning and does not block.
func TestWarnDriverAddons_MirrorImageWithoutManifestWarnsOnly(t *testing.T) {
	var installs []*fakeInstallStream
	conn := connWithBuiltin(fakeDriverClient{installs: &installs}, "intel-be202", true)

	var pf driverPreflight
	out := captureStderr(t, func() {
		pf = warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "", "", 0, true, "https://mirror.example.com/wendyos-images-public/os/rpi5.wendy")
	})
	if pf.blocking() || len(installs) != 0 {
		t.Fatalf("blocking=%v installs=%d, want a warning only", pf.blocking(), len(installs))
	}
	if !strings.Contains(out, "can't be checked — keep a cable handy") {
		t.Errorf("output %q lacks the keep-a-cable line", out)
	}
}

// A registry image the CLI serves locally has a known version: the CLI stages.
func TestWarnDriverAddons_ServedRegistryImageReplacesBuiltinFromNextBoot(t *testing.T) {
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "intel-be202", KernelVersion: "6.18.33-v8-16k", Path: "intel-be202.raw"},
	}, nil)
	var installs []*fakeInstallStream
	conn := connWithBuiltin(fakeDriverClient{installs: &installs}, "intel-be202", true)

	var pf driverPreflight
	out := captureStderr(t, func() {
		pf = warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", "", 0, true, localImageURL)
	})
	if pf.blocking() || len(installs) != 1 {
		t.Fatalf("blocking=%v installs=%d, want the CLI to stage one copy", pf.blocking(), len(installs))
	}
	want := "intel-be202: staged for kernel 6.18.33-v8-16k — it replaces the built-in copy from the next boot"
	if !strings.Contains(out, want) {
		t.Errorf("output %q lacks %q", out, want)
	}
}

func TestWarnDriverAddons_StagesInUseBuiltinForANewKernel(t *testing.T) {
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "intel-be202", KernelVersion: "6.19.0", Path: "intel-be202.raw"},
	}, nil)
	var installs []*fakeInstallStream
	conn := connWithBuiltin(fakeDriverClient{installs: &installs}, "intel-be202", true)

	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	if pf.blocking() {
		t.Fatalf("staged rebuild blocked: %+v", pf.unstaged)
	}
	if len(installs) != 1 || len(installs[0].specs) != 1 || !installs[0].specs[0].GetStageOnly() ||
		installs[0].specs[0].GetKernelVersion() != "6.19.0" {
		t.Fatalf("installs = %+v, want one stage-only rebuild for the target kernel", installs)
	}
}

func TestWarnDriverAddons_InUseBuiltinUnstagedWhenNoRebuildOrUnreadableRelease(t *testing.T) {
	for _, tc := range []struct {
		name string
		exts []extensionEntry
		err  error
	}{
		{"no rebuild and not bundled", []extensionEntry{{Name: "someone-else", KernelVersion: "6.18.33-v8-16k", Path: "p"}}, nil},
		{"release unreadable", nil, errors.New("manifest unreadable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubTargetRelease(t, tc.exts, nil, tc.err)
			pf := warnDriverAddonsBeforeUpdate(context.Background(), connWithBuiltin(fakeDriverClient{}, "intel-be202", true), "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
			if !pf.blocking() || len(pf.unstaged) != 1 || pf.unstaged[0].name != "intel-be202" {
				t.Fatalf("unstaged = %+v, want the bundled add-on blocking", pf.unstaged)
			}
		})
	}
}

func TestWarnDriverAddons_BuiltinBundledByTargetIsUnaffected(t *testing.T) {
	stubTargetRelease(t, []extensionEntry{
		{Name: "someone-else", KernelVersion: "6.19.0", Path: "p"},
	}, []string{"intel-be202"}, nil)
	var installs []*fakeInstallStream
	conn := connWithBuiltin(fakeDriverClient{installs: &installs}, "intel-be202", true)

	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	if pf.blocking() || len(installs) != 0 {
		t.Fatalf("pf = %+v installs = %d, want nothing staged and no block", pf, len(installs))
	}
}

func TestWarnDriverAddons_DataCopyNotBlockingWhenTargetBundlesIt(t *testing.T) {
	stubTargetRelease(t, []extensionEntry{
		{Name: "someone-else", KernelVersion: "6.19.0", Path: "p"},
	}, []string{"acme-nic"}, nil)

	pf := warnDriverAddonsBeforeUpdate(context.Background(), connWithAddons("acme-nic"), "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	if pf.blocking() {
		t.Fatalf("a /data copy the target bundles blocked: %+v", pf.unstaged)
	}
}

// A device whose only driver is a bundled one still gets a heading, so the line
// about it is not printed on its own.
func TestWarnDriverAddons_InUseBuiltinPrintedUnderAHeading(t *testing.T) {
	stubTargetRelease(t, nil, []string{"intel-be202"}, nil)
	out := captureStderr(t, func() {
		warnDriverAddonsBeforeUpdate(context.Background(), connWithBuiltin(fakeDriverClient{}, "intel-be202", true), "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	})
	want := []string{"1 built-in driver in use: intel-be202.", "  intel-be202: bundled in the target image"}
	if got := strings.Split(strings.TrimRight(out, "\n"), "\n"); !reflect.DeepEqual(got, want) {
		t.Errorf("output = %q, want %q", got, want)
	}
}

// With no release manifest the bundled copy cannot be checked, so it warns only.
func TestWarnDriverAddons_BuiltinWithNoManifestDoesNotBlock(t *testing.T) {
	stubTargetRelease(t, nil, nil, nil)
	pf := warnDriverAddonsBeforeUpdate(context.Background(), connWithBuiltin(fakeDriverClient{}, "intel-be202", true), "", "", "", 0, true, registryImageURL)
	if pf.blocking() {
		t.Fatalf("a bundled copy blocked a manifest-less update: %+v", pf.unstaged)
	}
	// A /data copy is still blocking in the same situation.
	if pf := warnDriverAddonsBeforeUpdate(context.Background(), connWithAddons("acme-nic"), "", "", "", 0, true, registryImageURL); !pf.blocking() {
		t.Error("a /data copy stopped blocking without a manifest")
	}
}

// A /data copy for the running kernel is what runs, so the bundled one is not at risk.
func TestWarnDriverAddons_ShadowedBuiltinNotAtRisk(t *testing.T) {
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "intel-be202", KernelVersion: "6.18.33-v8-16k", Path: "p"},
	}, nil)
	var installs []*fakeInstallStream
	conn := connWithBuiltin(fakeDriverClient{installs: &installs}, "intel-be202", true,
		&agentpbv2.InstalledDriver{Name: "intel-be202", KernelVersion: "6.18.33-v8-16k"})
	b := conn.DriverService.(fakeDriverClient).list.BuiltinDrivers[0]
	b.Overridden, b.Active = true, false

	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	if pf.blocking() || len(installs) != 0 {
		t.Fatalf("pf = %+v installs = %d, want the /data copy unaffected and nothing staged", pf, len(installs))
	}
}

// One preflight reads the target release once, however many add-ons need it:
// each read downloads two manifests, and a second read that fails would turn a
// bundled copy into "not bundled".
func TestWarnDriverAddons_ReadsTargetReleaseOnce(t *testing.T) {
	reads := stubTargetRelease(t, []extensionEntry{{Name: "acme-nic", KernelVersion: "6.18.33-v8-16k", Path: "p"}}, nil, nil)
	conn := connWithBuiltin(fakeDriverClient{}, "intel-be202", true,
		&agentpbv2.InstalledDriver{Name: "acme-nic", KernelVersion: "6.18.33-v8-16k"})

	warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	if *reads != 1 {
		t.Errorf("target release read %d times, want 1", *reads)
	}
}

// Ctrl-C during the pre-flight must stop the release read too.
func TestWarnDriverAddons_TargetReleaseUsesCallerContext(t *testing.T) {
	var got context.Context
	orig := targetReleaseFn
	targetReleaseFn = func(ctx context.Context, _, _ string, _ int) (deviceVersion, error) {
		got = ctx
		return deviceVersion{}, ctx.Err()
	}
	t.Cleanup(func() { targetReleaseFn = orig })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pf := warnDriverAddonsBeforeUpdate(ctx, connWithAddons("acme-nic"), "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	if got != ctx {
		t.Fatalf("release read with %v, want the caller's cancelled context", got)
	}
	// An interrupt ends the command; it is not an unreadable release to confirm.
	if pf.blocking() {
		t.Fatalf("unstaged = %+v, want none after an interrupt", pf.unstaged)
	}
}

// Whether a bundled copy is in use is the agent's call, including whether a
// /data copy overrides it.
func TestInUseBundledDriversUsesAgentOverride(t *testing.T) {
	inUse := func(b *agentpbv2.BuiltinDriver, installed ...*agentpbv2.InstalledDriver) []string {
		return inUseBundledDrivers(&agentpbv2.ListDriversResponse{
			KernelVersion: "6.18.33-v8-16k", Installed: installed, BuiltinDrivers: []*agentpbv2.BuiltinDriver{b},
		})
	}
	running := &agentpbv2.BuiltinDriver{Name: "intel-be202", Enabled: true, HardwarePresent: true, Active: true}
	if got := inUse(running, &agentpbv2.InstalledDriver{Name: "intel-be202", Unreadable: true}); len(got) != 1 {
		t.Errorf("an unreadable /data copy hid the bundled copy in use: %v", got)
	}
	overridden := &agentpbv2.BuiltinDriver{Name: "intel-be202", Enabled: true, HardwarePresent: true, Active: true, Overridden: true}
	if got := inUse(overridden); len(got) != 0 {
		t.Errorf("an overridden bundled copy counted as in use: %v", got)
	}
}

// In use means what the boot script links (enabled, card present, not
// overridden), not what runs now: an inactive copy still drives the card after a reboot.
func TestInUseBundledDriversFollowsTheBootScript(t *testing.T) {
	for _, tc := range []struct {
		state string
		want  bool
	}{
		{"active", true}, {"inactive", true}, {"off", false}, {"no card", false}, {"overridden", false},
	} {
		got := inUseBundledDrivers(&agentpbv2.ListDriversResponse{
			BuiltinDrivers: []*agentpbv2.BuiltinDriver{builtinDriver("intel-be202", tc.state)},
		})
		if (len(got) == 1) != tc.want {
			t.Errorf("%s: in use = %v, want %v", tc.state, got, tc.want)
		}
	}
}

func TestWarnDriverAddons_StagesInactiveBuiltinWithCard(t *testing.T) {
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "intel-be202", KernelVersion: "6.19.0", Path: "intel-be202.raw"},
	}, nil)
	var installs []*fakeInstallStream
	conn := connWithBuiltin(fakeDriverClient{installs: &installs}, "intel-be202", true)
	conn.DriverService.(fakeDriverClient).list.BuiltinDrivers[0].Active = false

	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	if pf.blocking() || len(installs) != 1 {
		t.Fatalf("pf = %+v installs = %d, want the inactive copy's rebuild staged", pf, len(installs))
	}
}

func TestWarnDriverAddons_BuiltinWithoutHardwareIgnored(t *testing.T) {
	reads := stubTargetRelease(t, nil, nil, errors.New("must not be needed"))
	var installs []*fakeInstallStream
	conn := connWithBuiltin(fakeDriverClient{installs: &installs}, "intel-be202", false)

	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	if pf.blocking() || len(installs) != 0 || *reads != 0 {
		t.Fatalf("pf = %+v installs = %d reads = %d, want a card-less copy ignored", pf, len(installs), *reads)
	}
}

func TestWarnDriverAddons_AmbiguousReleaseKernelBlocks(t *testing.T) {
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "acme-nic", KernelVersion: "6.19.0", Path: "a.raw"},
		{Name: "acme-nic", KernelVersion: "6.20.0", Path: "b.raw"},
	}, nil)

	pf := warnDriverAddonsBeforeUpdate(context.Background(), connWithAddons("acme-nic"), "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	if !pf.blocking() || len(pf.unstaged) != 1 || !strings.Contains(pf.unstaged[0].reason, "several kernels") {
		t.Fatalf("unstaged = %+v, want ambiguous release to block", pf.unstaged)
	}
}

func TestWarnDriverAddons_UnpinnedDriverNeedsNoKernelProof(t *testing.T) {
	conn := &grpcclient.AgentConnection{DriverService: fakeDriverClient{list: &agentpbv2.ListDriversResponse{
		KernelVersion: "6.18.33-v8-16k",
		Installed:     []*agentpbv2.InstalledDriver{{Name: "acme-firmware", KernelVersion: ""}},
	}}}
	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "", "", "", 0, true, registryImageURL)
	if pf.blocking() {
		t.Fatalf("unpinned add-on blocked a kernel update: %+v", pf.unstaged)
	}
}

// fakeInstallStream is one InstallDriver call: it records the spec the CLI sent
// and answers with the verdict the test asked for.
type fakeInstallStream struct {
	grpc.ClientStream
	specs []*agentpbv2.DriverSpec
	data  []byte
	fail  string
	done  bool
}

func (f *fakeInstallStream) Send(req *agentpbv2.InstallDriverRequest) error {
	if spec := req.GetSpec(); spec != nil {
		f.specs = append(f.specs, spec)
	}
	if chunk := req.GetChunk(); chunk != nil {
		f.data = append(f.data, chunk.GetData()...)
	}
	return nil
}

func (f *fakeInstallStream) CloseSend() error { return nil }

func (f *fakeInstallStream) Recv() (*agentpbv2.DriverApplyResponse, error) {
	if f.done {
		return nil, io.EOF
	}
	f.done = true
	if f.fail != "" {
		return &agentpbv2.DriverApplyResponse{ResponseType: &agentpbv2.DriverApplyResponse_Failed_{
			Failed: &agentpbv2.DriverApplyResponse_Failed{ErrorMessage: f.fail},
		}}, nil
	}
	return &agentpbv2.DriverApplyResponse{ResponseType: &agentpbv2.DriverApplyResponse_Completed_{
		Completed: &agentpbv2.DriverApplyResponse_Completed{},
	}}, nil
}

func (f fakeDriverClient) InstallDriver(context.Context, ...grpc.CallOption) (agentpbv2.WendyDriverService_InstallDriverClient, error) {
	st := &fakeInstallStream{fail: f.installFail}
	if f.installs != nil {
		*f.installs = append(*f.installs, st)
	}
	return st, nil
}

// driversDirWith writes placeholder images: the agent is faked here, so only the
// filenames matter.
func driversDirWith(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n+".raw"), []byte("image-"+n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// --drivers-dir stages the whole directory, including an add-on the device has
// not got: that is how a fresh air-gapped device is pre-loaded.
func TestWarnDriverAddons_DriversDirStagesEveryImage(t *testing.T) {
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "acme-nic", KernelVersion: "6.19.0", Path: "nic.raw"},
		{Name: "acme-npu", KernelVersion: "6.19.0", Path: "npu.raw"},
	}, nil)
	var installs []*fakeInstallStream
	conn := connWith(fakeDriverClient{installs: &installs}, "acme-nic")
	dir := driversDirWith(t, "acme-nic", "acme-npu")

	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", dir, 0, true, registryImageURL)
	if pf.blocking() {
		t.Fatalf("staging every image still blocked: %+v", pf)
	}
	if len(installs) != 2 {
		t.Fatalf("staged %d images, want both", len(installs))
	}
	for _, st := range installs {
		if len(st.specs) != 1 {
			t.Fatalf("stream sent %d specs, want 1", len(st.specs))
		}
		spec := st.specs[0]
		// Binding the declared version makes the agent reject an image for any
		// kernel other than the one represented by the OTA release.
		if !spec.GetStageOnly() || spec.GetKernelVersion() != "6.19.0" {
			t.Errorf("spec = %+v, want StageOnly for target kernel 6.19.0", spec)
		}
	}
}

// A device with nothing installed is the pre-load case: the directory must still
// be staged rather than the flag silently doing nothing.
// The built-in heading and its lines come out together, before the staging
// block, so nothing is left dangling under it.
func TestWarnDriverAddons_DriversDirPrintsBuiltinBlockBeforeStaging(t *testing.T) {
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "intel-be202", KernelVersion: "6.18.33-v8-16k", Path: "intel-be202.raw"},
	}, nil)
	conn := connWithBuiltin(fakeDriverClient{}, "intel-be202", true)
	dir := driversDirWith(t, "intel-be202")

	out := captureStderr(t, func() {
		warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", dir, 0, true, registryImageURL)
	})
	heading := strings.Index(out, "in use: intel-be202.")
	staging := strings.Index(out, "Staging driver add-ons from")
	if heading < 0 || staging < 0 || heading > staging {
		t.Fatalf("built-in block must precede the staging block:\n%s", out)
	}
	if strings.HasSuffix(strings.TrimSpace(out), "in use: intel-be202.") {
		t.Errorf("built-in heading is last with nothing under it:\n%s", out)
	}
}

func TestWarnDriverAddons_DriversDirPreloadsAnEmptyDevice(t *testing.T) {
	var installs []*fakeInstallStream
	conn := connWith(fakeDriverClient{installs: &installs})
	dir := driversDirWith(t, "acme-nic")

	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", dir, 0, true, registryImageURL)
	if pf.blocking() {
		t.Errorf("pre-loading blocked the update: %+v", pf)
	}
	if len(installs) != 1 {
		t.Fatalf("staged %d images, want 1", len(installs))
	}
}

// An installed add-on the directory has no image for is one the device loses on
// reboot, so it must block and say which.
func TestWarnDriverAddons_DriversDirMissingAnInstalledAddonBlocks(t *testing.T) {
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "acme-nic", KernelVersion: "6.19.0", Path: "nic.raw"},
	}, nil)
	conn := connWith(fakeDriverClient{}, "acme-nic", "acme-npu")
	dir := driversDirWith(t, "acme-nic")

	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", dir, 0, true, registryImageURL)
	if !pf.blocking() || len(pf.unstaged) != 1 {
		t.Fatalf("unstaged = %+v, want only acme-npu blocking", pf.unstaged)
	}
	if pf.unstaged[0].name != "acme-npu" || !strings.Contains(pf.unstaged[0].reason, "no acme-npu.raw") {
		t.Errorf("unstaged = %+v, want acme-npu named as missing", pf.unstaged[0])
	}
}

func TestWarnDriverAddons_DriversDirMissingAddonBundledByTargetDoesNotBlock(t *testing.T) {
	stubTargetRelease(t, []extensionEntry{
		{Name: "acme-nic", KernelVersion: "6.19.0", Path: "nic.raw"},
	}, []string{"acme-npu"}, nil)
	conn := connWith(fakeDriverClient{}, "acme-nic", "acme-npu")
	dir := driversDirWith(t, "acme-nic")

	if pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", dir, 0, true, registryImageURL); pf.blocking() {
		t.Fatalf("unstaged = %+v, want the bundled add-on not blocking", pf.unstaged)
	}
}

// A staging failure must be reported once, against the add-on whose image was
// there — never a second time as a missing file.
func TestWarnDriverAddons_DriversDirStagingFailureBlocksOnce(t *testing.T) {
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "acme-nic", KernelVersion: "6.19.0", Path: "nic.raw"},
	}, nil)
	conn := connWith(fakeDriverClient{installFail: "signature verification failed"}, "acme-nic")
	dir := driversDirWith(t, "acme-nic")

	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", dir, 0, true, registryImageURL)
	if !pf.blocking() || len(pf.unstaged) != 1 {
		t.Fatalf("unstaged = %+v, want acme-nic blocking exactly once", pf.unstaged)
	}
	if !strings.Contains(pf.unstaged[0].reason, "signature verification failed") {
		t.Errorf("reason = %q, want the agent's cause", pf.unstaged[0].reason)
	}
}

// A local or opaque artifact exposes no trustworthy target kernel. The images
// are still staged for an offline workflow, but filename coverage alone must not
// waive the OTA guard: the user has to explicitly accept the unverified match.
func TestWarnDriverAddons_DriversDirUnknownTargetStillBlocks(t *testing.T) {
	var installs []*fakeInstallStream
	conn := connWith(fakeDriverClient{installs: &installs}, "acme-nic")
	dir := driversDirWith(t, "acme-nic")

	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "", dir, 0, true, registryImageURL)
	if !pf.blocking() || len(pf.unstaged) != 1 {
		t.Fatalf("unstaged = %+v, want the unverified acme-nic to block", pf.unstaged)
	}
	if !strings.Contains(pf.unstaged[0].reason, "target kernel") {
		t.Errorf("reason = %q, want the unknown target kernel named", pf.unstaged[0].reason)
	}
	if len(installs) != 1 || len(installs[0].specs) != 1 || installs[0].specs[0].GetKernelVersion() != "" {
		t.Fatalf("offline staging specs = %+v, want one self-declared-kernel install", installs)
	}
}

// Several kernels in the release metadata cannot identify which one this
// device's OTA artifact boots. Staging remains possible, but it is not proof.
func TestWarnDriverAddons_DriversDirAmbiguousTargetStillBlocks(t *testing.T) {
	stubDriverExtensionsFor(t, []extensionEntry{
		{Name: "acme-nic", KernelVersion: "6.19.0", Path: "a.raw"},
		{Name: "acme-nic", KernelVersion: "6.20.0", Path: "b.raw"},
	}, nil)
	conn := connWith(fakeDriverClient{}, "acme-nic")
	dir := driversDirWith(t, "acme-nic")

	pf := warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", dir, 0, true, registryImageURL)
	if !pf.blocking() || len(pf.unstaged) != 1 || !strings.Contains(pf.unstaged[0].reason, "several kernels") {
		t.Fatalf("unstaged = %+v, want an ambiguous-target blocker", pf.unstaged)
	}
}

// A --drivers-dir the update cannot honour is an operator error, so it fails
// outright instead of becoming a prompt about the device.
func TestCheckDriversDir(t *testing.T) {
	withImages := driversDirWith(t, "acme-nic")
	conn := connWithAddons("acme-nic")

	if err := checkDriversDir(conn, withImages); err != nil {
		t.Errorf("a directory with images was rejected: %v", err)
	}
	if err := checkDriversDir(conn, t.TempDir()); err == nil {
		t.Error("an empty directory was accepted")
	}
	if err := checkDriversDir(&grpcclient.AgentConnection{}, withImages); err == nil {
		t.Error("a connection with no driver service was accepted")
	}
}

// Piped into CI there is nobody to ask, so the pre-flight has to fail with a
// message naming what would be lost and the way to override it.
func TestConfirmDriverPreflight_NonInteractiveAborts(t *testing.T) {
	err := confirmDriverPreflight(driverPreflight{
		unstaged: []unstagedAddon{{"acme-nic", "no rebuild published for 0.20.0"}},
	}, false)
	if err == nil {
		t.Fatal("a non-interactive run was allowed to proceed")
	}
	if !strings.Contains(err.Error(), "acme-nic") || !strings.Contains(err.Error(), "--no-drivers") {
		t.Errorf("error = %q, want the add-on named and --no-drivers offered", err)
	}
}

// --no-drivers says stage nothing and --drivers-dir says stage these; the pair is
// refused rather than one of them silently winning.
func TestOSUpdate_NoDriversWithDriversDirIsRejected(t *testing.T) {
	cmd := newOSUpdateCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--no-drivers", "--drivers-dir", t.TempDir()})
	// Asserting the message, not just an error: this command fails for plenty of
	// other reasons off a device, and any of them would pass a bare nil check.
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "--no-drivers cannot be combined with --drivers-dir") {
		t.Fatalf("err = %v, want the flag pair refused", err)
	}
}

func (f fakeDriverClient) EnableBuiltinDriver(_ context.Context, in *agentpbv2.EnableBuiltinDriverRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[agentpbv2.DriverApplyResponse], error) {
	if f.enables != nil {
		*f.enables = append(*f.enables, in.GetName())
	}
	if f.enableErr != nil {
		return nil, f.enableErr
	}
	return &fakeInstallStream{}, nil
}

// The /data add-on lines stay under their own heading; the built-in block
// comes last so none of them read as built-ins.
func TestWarnDriverAddons_DataAndBuiltinOutputOrder(t *testing.T) {
	stubTargetRelease(t, []extensionEntry{
		{Name: "acme-nic", KernelVersion: "6.18.33-v8-16k", Path: "p"},
	}, []string{"intel-be202"}, nil)
	conn := connWithBuiltin(fakeDriverClient{}, "intel-be202", true,
		&agentpbv2.InstalledDriver{Name: "acme-nic", KernelVersion: "6.18.33-v8-16k"})
	out := captureStderr(t, func() {
		warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	})
	want := []string{
		"\u26a0 1 driver add-on installed: acme-nic.",
		"An add-on is built for one exact kernel and stops loading if this update changes it.",
		"  acme-nic: unaffected \u2014 0.20.0 keeps kernel 6.18.33-v8-16k",
		"1 built-in driver in use: intel-be202.",
		"  intel-be202: bundled in the target image",
	}
	if got := strings.Split(strings.TrimRight(out, "\n"), "\n"); !reflect.DeepEqual(got, want) {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func preflightLines(t *testing.T, conn *grpcclient.AgentConnection) []string {
	t.Helper()
	out := captureStderr(t, func() {
		warnDriverAddonsBeforeUpdate(context.Background(), conn, "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
	})
	return strings.Split(strings.TrimRight(out, "\n"), "\n")
}

const (
	stagedFor619  = " staged for kernel 6.19.0 — it will load on the first boot of the new slot"
	noKernelLine  = "  target kernel could not be determined: the target release publishes no kernel metadata"
	dataHeading   = "⚠ 1 driver add-on installed: acme-nic."
	dataRule      = "An add-on is built for one exact kernel and stops loading if this update changes it."
	builtinHeader = "1 built-in driver in use: intel-be202."
)

// Every line about a bundled copy sits under the built-in heading, the staging
// verdict and an unknown target kernel included.
func TestWarnDriverAddons_BundledOnlyLinesFollowTheHeading(t *testing.T) {
	for _, tc := range []struct {
		name string
		exts []extensionEntry
		want string
	}{
		{"staged", []extensionEntry{{Name: "intel-be202", KernelVersion: "6.19.0", Path: "be.raw"}}, "  intel-be202:" + stagedFor619},
		{"kernel unknown", nil, noKernelLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubTargetRelease(t, tc.exts, nil, nil)
			got := preflightLines(t, connWithBuiltin(fakeDriverClient{}, "intel-be202", true))
			if want := []string{builtinHeader, tc.want}; !reflect.DeepEqual(got, want) {
				t.Errorf("output = %q, want %q", got, want)
			}
		})
	}
}

// With a /data add-on too, its lines come first and the bundled ones follow
// the built-in heading.
func TestWarnDriverAddons_DataThenBundledOnlyLines(t *testing.T) {
	for _, tc := range []struct {
		name string
		exts []extensionEntry
		want []string
	}{
		{"staged", []extensionEntry{
			{Name: "acme-nic", KernelVersion: "6.19.0", Path: "nic.raw"},
			{Name: "intel-be202", KernelVersion: "6.19.0", Path: "be.raw"},
		}, []string{dataHeading, dataRule, "  acme-nic:" + stagedFor619, builtinHeader, "  intel-be202:" + stagedFor619}},
		{"kernel unknown", nil, []string{dataHeading, dataRule, noKernelLine, builtinHeader, noKernelLine}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubTargetRelease(t, tc.exts, nil, nil)
			got := preflightLines(t, connWithBuiltin(fakeDriverClient{}, "intel-be202", true,
				&agentpbv2.InstalledDriver{Name: "acme-nic", KernelVersion: "6.18.33-v8-16k"}))
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("output = %q, want %q", got, tc.want)
			}
		})
	}
}

// A device without bundled drivers prints what it did before they existed.
func TestWarnDriverAddons_DataOnlyOutputUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name string
		exts []extensionEntry
		want []string
	}{
		{"staged", []extensionEntry{{Name: "acme-nic", KernelVersion: "6.19.0", Path: "nic.raw"}},
			[]string{dataHeading, dataRule, "  acme-nic:" + stagedFor619}},
		{"kernel unknown", nil, []string{dataHeading, dataRule, noKernelLine}},
		{"no rebuild", []extensionEntry{{Name: "someone-else", KernelVersion: "6.19.0", Path: "p"}},
			[]string{dataHeading, dataRule, "  acme-nic: no rebuild published for 0.20.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubTargetRelease(t, tc.exts, nil, nil)
			if got := preflightLines(t, connWithAddons("acme-nic")); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("output = %q, want %q", got, tc.want)
			}
		})
	}
}

const (
	registryImageURL = gcsBaseURL + "/os/rpi5/0.20.0/image.wendy"
	localImageURL    = "http://192.168.1.5:8123/image.wendy"
)

func TestDriverSameKernelRejectsMalformedRebuild(t *testing.T) {
	e := extensionEntry{Name: "intel-be202", KernelVersion: "6.18.33-v8-16k", Path: "driver.raw"}
	for desc, entries := range map[string][]extensionEntry{"duplicate": {e, e}, "missing path": {{Name: e.Name, KernelVersion: e.KernelVersion}}, "bad encoding": {{Name: e.Name, KernelVersion: e.KernelVersion, Path: e.Path, Signature: "!"}}} {
		t.Run(desc, func(t *testing.T) {
			stubDriverExtensionsFor(t, entries, nil)
			pf := warnDriverAddonsBeforeUpdate(context.Background(), connWithBuiltin(fakeDriverClient{}, e.Name, true), "raspberry-pi-5", "0.20.0", "", 0, true, registryImageURL)
			if !pf.blocking() {
				t.Error("update allowed despite unusable rebuild")
			}
		})
	}
}
