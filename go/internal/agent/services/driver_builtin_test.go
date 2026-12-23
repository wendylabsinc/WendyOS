package services

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func writeBuiltin(t *testing.T, svc *DriverService, name string, raw []byte, conf string) {
	t.Helper()
	if err := os.MkdirAll(svc.builtinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if raw != nil {
		if err := os.WriteFile(filepath.Join(svc.builtinDir, name+".raw"), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(svc.builtinDir, name+".conf"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writePCI(t *testing.T, svc *DriverService, slot, vendor, device string) {
	t.Helper()
	dir := filepath.Join(svc.pciDevicesDir, slot)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for f, v := range map[string]string{"vendor": vendor, "device": device} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestListDrivers_ReportsBuiltinWithoutCard(t *testing.T) {
	svc := newTestDriverService(t, nil)
	writeBuiltin(t, svc, "wendyos-hello", driverImage(t, "a"), "version 1.0\npci 8086:272b\n")
	resp, err := svc.ListDrivers(context.Background(), &agentpbv2.ListDriversRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetInstalled()) != 0 {
		t.Fatalf("installed = %v, want none", resp.GetInstalled())
	}
	b := resp.GetBuiltinDrivers()
	if len(b) != 1 || b[0].GetName() != "wendyos-hello" || b[0].GetVersion() != "1.0" ||
		!b[0].GetEnabled() || b[0].GetHardwarePresent() || b[0].GetActive() {
		t.Fatalf("builtin = %v", b)
	}
}

func TestListDrivers_BuiltinDisabledByMarker(t *testing.T) {
	svc := newTestDriverService(t, nil)
	writeBuiltin(t, svc, "wendyos-hello", driverImage(t, "a"), "pci 8086:272b\n")
	if err := os.MkdirAll(svc.disabledDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(svc.disabledDir, "wendyos-hello"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	resp, err := svc.ListDrivers(context.Background(), &agentpbv2.ListDriversRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if b := resp.GetBuiltinDrivers(); len(b) != 1 || b[0].GetEnabled() {
		t.Fatalf("builtin = %v, want one disabled", b)
	}
}

func TestListDrivers_BuiltinHardwarePresent(t *testing.T) {
	svc := newTestDriverService(t, nil)
	writeBuiltin(t, svc, "wendyos-hello", driverImage(t, "a"), "pci 8086:272b\n")
	writePCI(t, svc, "0000:01:00.0", "0x8086", "0x272B")
	resp, err := svc.ListDrivers(context.Background(), &agentpbv2.ListDriversRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if b := resp.GetBuiltinDrivers(); len(b) != 1 || !b[0].GetHardwarePresent() {
		t.Fatalf("builtin = %v, want card present", b)
	}
}

// A copy in another kernel's bucket is never linked on this one, so only the
// buckets the boot script reads count as an override.
func TestListDrivers_BuiltinOverriddenByDataCopy(t *testing.T) {
	for _, tc := range []struct {
		bucket string
		want   bool
	}{{"", false}, {testKernel, true}, {"any", true}, {"flat", true}, {"6.1.0-old", false}} {
		svc := newTestDriverService(t, nil)
		writeBuiltin(t, svc, "wendyos-hello", driverImage(t, "a"), "pci 8086:272b\n")
		switch tc.bucket {
		case "":
		case "flat":
			writeTestFile(t, filepath.Join(svc.enabledDir, "wendyos-hello.raw"), "x")
		default:
			writeTestFile(t, svc.rawPath(tc.bucket, "wendyos-hello"), "x")
		}
		resp, err := svc.ListDrivers(context.Background(), &agentpbv2.ListDriversRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if b := resp.GetBuiltinDrivers(); len(b) != 1 || b[0].GetOverridden() != tc.want {
			t.Errorf("bucket %q: builtin = %v, want overridden=%v", tc.bucket, b, tc.want)
		}
	}
}

func TestListDrivers_SkipsHalfPresentBuiltin(t *testing.T) {
	svc := newTestDriverService(t, nil)
	writeBuiltin(t, svc, "no-raw", nil, "pci 8086:272b\n")
	writeBuiltin(t, svc, "bad-conf", driverImage(t, "a"), "bogus\n")
	resp, err := svc.ListDrivers(context.Background(), &agentpbv2.ListDriversRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if b := resp.GetBuiltinDrivers(); len(b) != 0 {
		t.Fatalf("builtin = %v, want none", b)
	}
}

func TestShadowedByData(t *testing.T) {
	svc := newTestDriverService(t, nil)
	if svc.shadowedByData("x") {
		t.Fatal("shadowed with no copy")
	}
	for _, dir := range []string{"6.6.0-test", "any", ""} {
		d := filepath.Join(svc.enabledDir, dir)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(d, "x.raw")
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if !svc.shadowedByData("x") {
			t.Fatalf("not shadowed by %q", dir)
		}
		os.Remove(p)
	}
}

func TestParseBuiltinSidecar_AcceptsVersionAndPCI(t *testing.T) {
	v, pci, err := parseBuiltinSidecar(strings.NewReader("version 2026.10.26\npci 1234:5678\npci 8086:272B\n"))
	if err != nil || v != "2026.10.26" || !reflect.DeepEqual(pci, []string{"1234:5678", "8086:272b"}) {
		t.Fatalf("got %q %v %v", v, pci, err)
	}
}

func TestParseBuiltinSidecar_Parity(t *testing.T) {
	comments := func(n int) string { return strings.Repeat("# c\n", n) }
	cases := []struct {
		name, in string
		ok       bool
	}{
		{"unknown directive", "pci 8086:272b\nfoo bar\n", false},
		{"no pci", "version 1\n", false},
		{"non-hex id", "pci 8086:27zz\n", false},
		{"crlf rejected", "pci 8086:272b\r\n", false},
		{"tab separated", "pci\t8086:272b\n", true},
		{"leading space comment", "  # note\npci 8086:272b\n", true},
		{"trailing note after pci", "pci 8086:272b # note\n", false},
		{"no trailing newline", "pci 8086:272b", true},
		{"two versions", "version 1\nversion 2\npci 8086:272b\n", false},
		{"bad version char", "version 1/2\npci 8086:272b\n", false},
		{"version extra token", "version 1 2\npci 8086:272b\n", false},
		{"32 lines", comments(31) + "pci 8086:272b\n", true},
		{"33 lines", comments(32) + "pci 8086:272b\n", false},
		{"33 lines no newline", comments(32) + "pci 8086:272b", false},
		{"blank space tail not a line", comments(31) + "pci 8086:272b\n  ", true},
		{"blank tab tail not a line", comments(31) + "pci 8086:272b\n\t", true},
		{"NUL in directive", "pci\x00 8086:272b\n", true},
		{"NUL after id", "pci 8086:272b\x00\n", true},
		{"4096 bytes", "pci 8086:272b\n# " + strings.Repeat("a", 4096-len("pci 8086:272b\n# ")-1) + "\n", true},
		{"4097 bytes", "pci 8086:272b\n# " + strings.Repeat("a", 4097-len("pci 8086:272b\n# ")-1) + "\n", false},
	}
	for _, c := range cases {
		_, _, err := parseBuiltinSidecar(strings.NewReader(c.in))
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestListDrivers_WarnsOnConflessBuiltin(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	svc := newTestDriverService(t, nil)
	svc.logger = zap.New(core)
	writeBuiltin(t, svc, "no-conf", driverImage(t, "a"), "")
	if err := os.Remove(filepath.Join(svc.builtinDir, "no-conf.conf")); err != nil {
		t.Fatal(err)
	}
	if got := svc.builtinCopies(); len(got) != 0 || logs.Len() != 1 {
		t.Fatalf("copies=%v warns=%d, want none and 1", got, logs.Len())
	}
}

func TestListDrivers_BuiltinActiveFollowsShadowAndMarker(t *testing.T) {
	svc := newTestDriverService(t, nil)
	n := "wendyos-hello"
	writeBuiltin(t, svc, n, driverImage(t, "a"), "pci 8086:272b\n")
	for _, d := range []string{filepath.Join(svc.privatePayloadDir, n), filepath.Join(svc.activeStateDir, n)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for p, c := range map[string]string{
		filepath.Join(svc.activeStateDir, n, "files"): "",
		filepath.Join(svc.bakedModulesDir, n+".conf"): "hello\n",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	svc.loadedModules = func() []string { return []string{"hello"} }
	active := func() bool {
		resp, err := svc.ListDrivers(context.Background(), &agentpbv2.ListDriversRequest{})
		if err != nil || len(resp.GetBuiltinDrivers()) != 1 {
			t.Fatalf("resp=%v err=%v", resp, err)
		}
		return resp.GetBuiltinDrivers()[0].GetActive()
	}
	if !active() {
		t.Fatal("want active")
	}
	marker := filepath.Join(svc.disabledDir, n)
	os.MkdirAll(svc.disabledDir, 0o755)
	os.WriteFile(marker, nil, 0o644)
	if active() {
		t.Fatal("disabled must not be active")
	}
	os.Remove(marker)
	shadow := filepath.Join(svc.enabledDir, "any", n+".raw")
	os.MkdirAll(filepath.Dir(shadow), 0o755)
	os.WriteFile(shadow, []byte("x"), 0o644)
	if active() {
		t.Fatal("shadowed must not be active")
	}
}

func markerPath(svc *DriverService, name string) string {
	return filepath.Join(svc.disabledDir, name)
}

func writeMarker(t *testing.T, svc *DriverService, name string) {
	t.Helper()
	writeTestFile(t, markerPath(svc, name), "")
}

func hasFile(path string) bool { _, err := os.Stat(path); return err == nil }

func removeStream(t *testing.T, svc *DriverService) *fakeRemoveStream {
	t.Helper()
	stream := &fakeRemoveStream{}
	if err := svc.RemoveDriver(&agentpbv2.RemoveDriverRequest{Name: "wendyos-hello"}, stream); err != nil {
		t.Fatalf("RemoveDriver: %v", err)
	}
	return stream
}

func TestRemoveDriver_BuiltinOnlyWritesMarker(t *testing.T) {
	svc := newTestDriverService(t, nil)
	writeBuiltin(t, svc, "wendyos-hello", driverImage(t, "a"), "pci 8086:272b\n")
	stream := removeStream(t, svc)
	if !stream.completed || stream.failed {
		t.Fatalf("completed=%v failed=%v", stream.completed, stream.failed)
	}
	if !hasFile(markerPath(svc, "wendyos-hello")) {
		t.Error("marker not written")
	}
	if copies, _ := svc.installedCopies(); len(copies) != 0 {
		t.Errorf("unexpected /data copies: %v", copies)
	}
}

func TestRemoveDriver_DisabledBuiltinIsNotInstalled(t *testing.T) {
	svc := newTestDriverService(t, nil)
	writeBuiltin(t, svc, "wendyos-hello", driverImage(t, "a"), "pci 8086:272b\n")
	writeMarker(t, svc, "wendyos-hello")
	stream := removeStream(t, svc)
	if !stream.failed || !strings.Contains(stream.failMsg, "is not installed") {
		t.Errorf("failed=%v msg=%q, want a not-installed failure", stream.failed, stream.failMsg)
	}
}

func installHello(t *testing.T, svc *DriverService, payload []byte, stage bool) error {
	t.Helper()
	return svc.InstallFromURL(context.Background(), DriverInstallSpec{
		Name:          "wendyos-hello",
		KernelVersion: "6.6.0-test",
		SHA256:        sha256Hex(payload),
		ArtifactURL:   "https://example/x.raw",
		ModulesLoad:   []string{"wendyos_hello"},
		StageOnly:     stage,
	})
}

func TestRemoveDriver_DataCopyAlsoWritesMarker(t *testing.T) {
	payload := driverImage(t, "a")
	svc := newTestDriverService(t, payload)
	if err := installHello(t, svc, payload, false); err != nil {
		t.Fatal(err)
	}
	if stream := removeStream(t, svc); !stream.completed {
		t.Fatal("remove did not complete")
	}
	if !hasFile(markerPath(svc, "wendyos-hello")) {
		t.Error("marker not written")
	}
}

func TestRemoveDriver_FailedApplyRestoresMarkerState(t *testing.T) {
	svc := newTestDriverService(t, nil)
	writeBuiltin(t, svc, "wendyos-hello", driverImage(t, "a"), "pci 8086:272b\n")
	writePCI(t, svc, "0000:01:00.0", "0x8086", "0x272b") // merged, so the removal refreshes
	writeMarker(t, svc, "other")
	svc.applyScript = testExecutable(t, "false")
	svc.mergedExtensions = func(context.Context) ([]string, error) { return nil, os.ErrInvalid }
	if stream := removeStream(t, svc); !stream.failed {
		t.Fatal("remove should fail")
	}
	if hasFile(markerPath(svc, "wendyos-hello")) {
		t.Error("marker left behind after rollback")
	}
	if !hasFile(markerPath(svc, "other")) {
		t.Error("unrelated marker disturbed")
	}
}

func TestInstallFromURL_ClearsMarker(t *testing.T) {
	payload := driverImage(t, "a")
	svc := newTestDriverService(t, payload)
	writeMarker(t, svc, "wendyos-hello")
	if err := installHello(t, svc, payload, false); err != nil {
		t.Fatal(err)
	}
	if hasFile(markerPath(svc, "wendyos-hello")) {
		t.Error("marker still present after install")
	}
}

func TestInstallFromURL_FailedApplyKeepsMarker(t *testing.T) {
	payload := driverImage(t, "a")
	svc := newTestDriverService(t, payload)
	writeMarker(t, svc, "wendyos-hello")
	svc.applyScript = testExecutable(t, "false")
	if err := installHello(t, svc, payload, false); err == nil {
		t.Fatal("install should fail")
	}
	if !hasFile(markerPath(svc, "wendyos-hello")) {
		t.Error("marker lost on failed install")
	}
}

func TestInstallFromURL_StageOnlyLeavesMarker(t *testing.T) {
	payload := driverImage(t, "a")
	svc := newTestDriverService(t, payload)
	writeMarker(t, svc, "wendyos-hello")
	if err := installHello(t, svc, payload, true); err != nil {
		t.Fatal(err)
	}
	if !hasFile(markerPath(svc, "wendyos-hello")) {
		t.Error("stage-only install cleared the marker")
	}
}

// failSyncOnce makes the next marker persist step fail, after the file change.
func failSyncOnce(t *testing.T) {
	t.Helper()
	orig := syncDirFn
	failed := false
	syncDirFn = func(p string) error {
		if !failed {
			failed = true
			return os.ErrPermission
		}
		return orig(p)
	}
	t.Cleanup(func() { syncDirFn = orig })
}

func TestRemoveDriver_MarkerWriteFailureRestoresMarkerState(t *testing.T) {
	payload := driverImage(t, "a")
	svc := newTestDriverService(t, payload)
	if err := installHello(t, svc, payload, false); err != nil {
		t.Fatal(err)
	}
	failSyncOnce(t)
	if stream := removeStream(t, svc); !stream.failed {
		t.Fatal("remove should fail")
	}
	if hasFile(markerPath(svc, "wendyos-hello")) {
		t.Error("half-written marker left behind")
	}
	if !hasFile(svc.rawPath(testKernel, "wendyos-hello")) {
		t.Error("/data copy not restored")
	}
}

func TestInstallFromURL_MarkerClearFailureRestoresMarker(t *testing.T) {
	payload := driverImage(t, "a")
	svc := newTestDriverService(t, payload)
	writeMarker(t, svc, "wendyos-hello")
	failSyncOnce(t)
	if err := installHello(t, svc, payload, false); err == nil {
		t.Fatal("install should fail")
	}
	if !hasFile(markerPath(svc, "wendyos-hello")) {
		t.Error("marker lost although the install failed")
	}
}

func TestRemoveDriver_FailedApplyKeepsExistingMarker(t *testing.T) {
	payload := driverImage(t, "a")
	svc := newTestDriverService(t, payload)
	if err := installHello(t, svc, payload, false); err != nil {
		t.Fatal(err)
	}
	writeMarker(t, svc, "wendyos-hello")
	svc.applyScript = testExecutable(t, "false")
	svc.mergedExtensions = func(context.Context) ([]string, error) { return nil, os.ErrInvalid }
	if stream := removeStream(t, svc); !stream.failed {
		t.Fatal("remove should fail")
	}
	if !hasFile(markerPath(svc, "wendyos-hello")) {
		t.Error("pre-existing marker lost on rollback")
	}
}

func TestRemoveDriver_SettledRemovalKeepsMarker(t *testing.T) {
	payload := driverImage(t, "a")
	svc := newTestDriverService(t, payload)
	if err := installHello(t, svc, payload, false); err != nil {
		t.Fatal(err)
	}
	svc.applyScript = testExecutable(t, "false") // a neighbour's failure
	svc.mergedExtensions = func(context.Context) ([]string, error) { return []string{"other"}, nil }
	if stream := removeStream(t, svc); !stream.completed {
		t.Fatal("settled removal should complete")
	}
	if !hasFile(markerPath(svc, "wendyos-hello")) {
		t.Error("marker dropped for a kept removal")
	}
}

// recordingApply logs whether the marker exists at the moment apply runs.
func recordingApply(t *testing.T, svc *DriverService) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "seen")
	script := filepath.Join(t.TempDir(), "apply.sh")
	body := "#!/bin/sh\nif [ -e '" + markerPath(svc, "wendyos-hello") + "' ]; then echo present >> '" + out + "'; else echo absent >> '" + out + "'; fi\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	svc.applyScript = script
	return out
}

func TestMarkerOrderRelativeToApply(t *testing.T) {
	payload := driverImage(t, "a")
	svc := newTestDriverService(t, payload)
	writeMarker(t, svc, "wendyos-hello")
	seen := recordingApply(t, svc)
	if err := installHello(t, svc, payload, false); err != nil {
		t.Fatal(err)
	}
	removeStream(t, svc)
	got, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	if want := "absent\npresent\n"; string(got) != want {
		t.Errorf("marker seen by apply = %q, want %q (install, then remove)", got, want)
	}
}

func enableStream(t *testing.T, svc *DriverService, name string) *fakeRemoveStream {
	t.Helper()
	stream := &fakeRemoveStream{}
	if err := svc.EnableBuiltinDriver(&agentpbv2.EnableBuiltinDriverRequest{Name: name}, stream); err != nil {
		t.Fatalf("EnableBuiltinDriver: %v", err)
	}
	return stream
}

// argsApply records the arguments of every apply run.
func argsApply(t *testing.T, svc *DriverService) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "args")
	script := filepath.Join(t.TempDir(), "apply.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"$*\" >> '"+out+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	svc.applyScript = script
	return out
}

func TestEnableBuiltinDriver_ClearsMarkerAndApplies(t *testing.T) {
	svc := newTestDriverService(t, nil)
	writeBuiltin(t, svc, "wendyos-hello", driverImage(t, "a"), "pci 8086:272b\n")
	writePCI(t, svc, "0000:01:00.0", "0x8086", "0x272b")
	writeMarker(t, svc, "wendyos-hello")
	stream := enableStream(t, svc, "wendyos-hello")
	if !stream.completed || stream.failed || stream.rebootRequired {
		t.Fatalf("completed=%v failed=%v reboot=%v msg=%q", stream.completed, stream.failed, stream.rebootRequired, stream.failMsg)
	}
	if hasFile(markerPath(svc, "wendyos-hello")) {
		t.Error("marker not cleared")
	}
}

func TestEnableBuiltinDriver_RemovesDataCopies(t *testing.T) {
	payload := driverImage(t, "a")
	svc := newTestDriverService(t, payload)
	writeBuiltin(t, svc, "wendyos-hello", payload, "pci 8086:272b\n")
	if err := installHello(t, svc, payload, false); err != nil {
		t.Fatal(err)
	}
	if stream := enableStream(t, svc, "wendyos-hello"); !stream.completed {
		t.Fatalf("enable failed: %q", stream.failMsg)
	}
	if copies, _ := svc.installedCopies(); len(copies) != 0 {
		t.Errorf("/data copies left: %v", copies)
	}
}

func TestEnableBuiltinDriver_NoCardStillEnables(t *testing.T) {
	svc := newTestDriverService(t, nil)
	writeBuiltin(t, svc, "wendyos-hello", driverImage(t, "a"), "pci 8086:272b\n")
	writeMarker(t, svc, "wendyos-hello")
	stream := enableStream(t, svc, "wendyos-hello")
	if !stream.completed || !slices.Contains(stream.phases, "enabled; no card present") {
		t.Errorf("completed=%v phases=%v", stream.completed, stream.phases)
	}
	if hasFile(markerPath(svc, "wendyos-hello")) {
		t.Error("marker not cleared")
	}
}

func TestEnableBuiltinDriver_UnknownNameFails(t *testing.T) {
	svc := newTestDriverService(t, nil)
	stream := enableStream(t, svc, "wendyos-hello")
	if !stream.failed || !strings.Contains(stream.failMsg, "has no built-in copy") {
		t.Errorf("failed=%v msg=%q", stream.failed, stream.failMsg)
	}
}

func TestEnableBuiltinDriver_FailedApplyRestoresState(t *testing.T) {
	payload := driverImage(t, "a")
	svc := newTestDriverService(t, payload)
	writeBuiltin(t, svc, "wendyos-hello", payload, "pci 8086:272b\n")
	writePCI(t, svc, "0000:01:00.0", "0x8086", "0x272b")
	if err := installHello(t, svc, payload, false); err != nil {
		t.Fatal(err)
	}
	writeMarker(t, svc, "wendyos-hello")
	svc.applyScript = testExecutable(t, "false")
	stream := enableStream(t, svc, "wendyos-hello")
	if !stream.failed || !strings.Contains(stream.failMsg, "apply failed") {
		t.Fatalf("failed=%v msg=%q", stream.failed, stream.failMsg)
	}
	if !hasFile(markerPath(svc, "wendyos-hello")) {
		t.Error("marker not restored")
	}
	if !hasFile(svc.rawPath(testKernel, "wendyos-hello")) {
		t.Error("/data copy not restored")
	}
}

func TestEnableBuiltinDriver_NoCardNoDataCopySkipsApply(t *testing.T) {
	svc := newTestDriverService(t, nil)
	writeBuiltin(t, svc, "wendyos-hello", driverImage(t, "a"), "pci 8086:272b\n")
	writeMarker(t, svc, "wendyos-hello")
	args := argsApply(t, svc)
	if stream := enableStream(t, svc, "wendyos-hello"); !stream.completed {
		t.Fatalf("enable failed: %q", stream.failMsg)
	}
	if hasFile(args) {
		t.Error("apply ran although nothing changed in the merged set")
	}
}

func TestEnableBuiltinDriver_NoCardDataCopyRefreshes(t *testing.T) {
	payload := driverImage(t, "a")
	svc := newTestDriverService(t, payload)
	writeBuiltin(t, svc, "wendyos-hello", payload, "pci 8086:272b\n")
	if err := installHello(t, svc, payload, false); err != nil {
		t.Fatal(err)
	}
	args := argsApply(t, svc)
	if stream := enableStream(t, svc, "wendyos-hello"); !stream.completed {
		t.Fatalf("enable failed: %q", stream.failMsg)
	}
	got, _ := os.ReadFile(args)
	if string(got) != "\n" {
		t.Errorf("apply args = %q, want one bare refresh", got)
	}
}

func TestEnableBuiltinDriver_NoCardSettledApplyFailureCompletes(t *testing.T) {
	payload := driverImage(t, "a")
	svc := newTestDriverService(t, payload)
	writeBuiltin(t, svc, "wendyos-hello", payload, "pci 8086:272b\n")
	if err := installHello(t, svc, payload, false); err != nil {
		t.Fatal(err)
	}
	writeMarker(t, svc, "wendyos-hello")
	svc.applyScript = testExecutable(t, "false") // a neighbour's failure
	svc.mergedExtensions = func(context.Context) ([]string, error) { return []string{"other"}, nil }
	stream := enableStream(t, svc, "wendyos-hello")
	if !stream.completed || stream.failed {
		t.Fatalf("completed=%v failed=%v msg=%q", stream.completed, stream.failed, stream.failMsg)
	}
	if hasFile(markerPath(svc, "wendyos-hello")) {
		t.Error("marker kept for a settled enable")
	}
}

func TestEnableBuiltinDriver_NoCardUnsettledApplyFailureRollsBack(t *testing.T) {
	payload := driverImage(t, "a")
	svc := newTestDriverService(t, payload)
	writeBuiltin(t, svc, "wendyos-hello", payload, "pci 8086:272b\n")
	if err := installHello(t, svc, payload, false); err != nil {
		t.Fatal(err)
	}
	writeMarker(t, svc, "wendyos-hello")
	svc.applyScript = testExecutable(t, "false")
	svc.mergedExtensions = func(context.Context) ([]string, error) { return nil, os.ErrInvalid }
	if stream := enableStream(t, svc, "wendyos-hello"); !stream.failed {
		t.Fatal("unsettled refresh should fail")
	}
	if !hasFile(markerPath(svc, "wendyos-hello")) || !hasFile(svc.rawPath(testKernel, "wendyos-hello")) {
		t.Error("state not restored")
	}
}

func TestEnableBuiltinDriver_MarkerClearFailureRestoresState(t *testing.T) {
	payload := driverImage(t, "a")
	svc := newTestDriverService(t, payload)
	writeBuiltin(t, svc, "wendyos-hello", payload, "pci 8086:272b\n")
	if err := installHello(t, svc, payload, false); err != nil {
		t.Fatal(err)
	}
	writeMarker(t, svc, "wendyos-hello")
	failSyncOnce(t)
	if stream := enableStream(t, svc, "wendyos-hello"); !stream.failed {
		t.Fatal("enable should fail")
	}
	if !hasFile(markerPath(svc, "wendyos-hello")) || !hasFile(svc.rawPath(testKernel, "wendyos-hello")) {
		t.Error("state not restored")
	}
}

func writeFlatCopy(t *testing.T, svc *DriverService, name string) (raw, conf string) {
	t.Helper()
	raw = filepath.Join(svc.enabledDir, name+".raw")
	conf = filepath.Join(svc.modulesDir, name+".conf")
	writeTestFile(t, raw, "flat")
	writeTestFile(t, conf, "wendyos_hello\n")
	return raw, conf
}

func TestEnableBuiltinDriver_RemovesFlatCopy(t *testing.T) {
	svc := newTestDriverService(t, nil)
	writeBuiltin(t, svc, "wendyos-hello", driverImage(t, "a"), "pci 8086:272b\n")
	writePCI(t, svc, "0000:01:00.0", "0x8086", "0x272b")
	raw, conf := writeFlatCopy(t, svc, "wendyos-hello")
	if stream := enableStream(t, svc, "wendyos-hello"); !stream.completed {
		t.Fatalf("enable failed: %q", stream.failMsg)
	}
	if svc.shadowedByData("wendyos-hello") || hasFile(raw) || hasFile(conf) {
		t.Error("flat copy still shadows the bundled one")
	}
}

func TestEnableBuiltinDriver_FailedApplyRestoresFlatCopy(t *testing.T) {
	svc := newTestDriverService(t, nil)
	writeBuiltin(t, svc, "wendyos-hello", driverImage(t, "a"), "pci 8086:272b\n")
	writePCI(t, svc, "0000:01:00.0", "0x8086", "0x272b")
	raw, conf := writeFlatCopy(t, svc, "wendyos-hello")
	svc.applyScript = testExecutable(t, "false")
	if stream := enableStream(t, svc, "wendyos-hello"); !stream.failed {
		t.Fatal("enable should fail")
	}
	if !hasFile(raw) || !hasFile(conf) {
		t.Error("flat copy not restored")
	}
}

func TestRemoveDriver_FlatOnlyCopyIsRemoved(t *testing.T) {
	svc := newTestDriverService(t, nil)
	raw, conf := writeFlatCopy(t, svc, "wendyos-hello")
	if stream := removeStream(t, svc); !stream.completed {
		t.Fatalf("remove failed: %q", stream.failMsg)
	}
	if hasFile(raw) || hasFile(conf) {
		t.Error("flat copy survived the removal")
	}
}

// A plain install on a device whose bundled Wi-Fi driver already runs must not
// reload it: that drops the link the operator may be connected over.
func TestEnableBuiltinDriver_AlreadyActiveSkipsApply(t *testing.T) {
	svc := newTestDriverService(t, nil)
	activeBuiltin(t, svc, "wendyos-hello")
	args := argsApply(t, svc)
	stream := enableStream(t, svc, "wendyos-hello")
	if !stream.completed || stream.failed || !slices.Contains(stream.phases, "already active") {
		t.Fatalf("completed=%v failed=%v phases=%v msg=%q", stream.completed, stream.failed, stream.phases, stream.failMsg)
	}
	if hasFile(args) {
		t.Error("apply reloaded a driver that was already active")
	}
}

func TestEnableBuiltinDriver_InactiveWithCardApplies(t *testing.T) {
	svc := newTestDriverService(t, nil)
	activeBuiltin(t, svc, "wendyos-hello")
	svc.loadedModules = func() []string { return nil } // merged, but its module is not loaded
	args := argsApply(t, svc)
	if stream := enableStream(t, svc, "wendyos-hello"); !stream.completed {
		t.Fatalf("enable failed: %q", stream.failMsg)
	}
	if got, _ := os.ReadFile(args); string(got) != "wendyos-hello\n" {
		t.Errorf("apply args = %q, want one apply for the driver", got)
	}
}

// Without its card the bundled copy was never merged, so a refresh would only
// reload every other add-on.
func TestRemoveDriver_BuiltinOnlyNoCardSkipsApply(t *testing.T) {
	svc := newTestDriverService(t, nil)
	writeBuiltin(t, svc, "wendyos-hello", driverImage(t, "a"), "pci 8086:272b\n")
	args := argsApply(t, svc)
	stream := removeStream(t, svc)
	if !stream.completed || stream.failed {
		t.Fatalf("completed=%v failed=%v msg=%q", stream.completed, stream.failed, stream.failMsg)
	}
	if !hasFile(markerPath(svc, "wendyos-hello")) {
		t.Error("marker not written")
	}
	if hasFile(args) {
		t.Error("apply ran for a bundled copy that was never merged")
	}
}

func TestRemoveDriver_BuiltinOnlyWithCardRefreshes(t *testing.T) {
	svc := newTestDriverService(t, nil)
	activeBuiltin(t, svc, "wendyos-hello")
	args := argsApply(t, svc)
	stream := removeStream(t, svc)
	if !stream.completed || !stream.rebootRequired {
		t.Fatalf("completed=%v reboot=%v msg=%q", stream.completed, stream.rebootRequired, stream.failMsg)
	}
	if got, _ := os.ReadFile(args); string(got) != "\n" {
		t.Errorf("apply args = %q, want one bare refresh", got)
	}
}

// The first marker creates disabled/, and that entry is only durable once its
// parent is synced too.
func TestSetBuiltinDisabled_SyncsParentOfNewDir(t *testing.T) {
	svc := newTestDriverService(t, nil)
	var synced []string
	orig := syncDirFn
	syncDirFn = func(p string) error { synced = append(synced, p); return orig(p) }
	t.Cleanup(func() { syncDirFn = orig })

	if err := svc.setBuiltinDisabled("a", true); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(svc.disabledDir)
	if !slices.Contains(synced, parent) {
		t.Errorf("synced %v, want the parent %s of the new dir", synced, parent)
	}
	synced = nil
	if err := svc.setBuiltinDisabled("b", true); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(synced, parent) {
		t.Errorf("synced %v: parent synced again although the dir already existed", synced)
	}
}

// On a fresh /data the first marker creates extensions/ too, so /data must be
// synced as well as extensions/.
func TestSetBuiltinDisabled_SyncsEveryNewDir(t *testing.T) {
	svc := newTestDriverService(t, nil)
	data := t.TempDir()
	svc.disabledDir = filepath.Join(data, "extensions", "disabled")
	var synced []string
	orig := syncDirFn
	syncDirFn = func(p string) error { synced = append(synced, p); return orig(p) }
	t.Cleanup(func() { syncDirFn = orig })

	if err := svc.setBuiltinDisabled("a", true); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{data, filepath.Join(data, "extensions")} {
		if !slices.Contains(synced, dir) {
			t.Errorf("synced %v, want %s, the parent of a new dir", synced, dir)
		}
	}
}

// The /data copy is the operator's own install, so its deletion is said aloud.
func TestEnableBuiltinDriver_ReportsRemovedDataCopy(t *testing.T) {
	for _, card := range []bool{true, false} {
		payload := driverImage(t, "a")
		svc := newTestDriverService(t, payload)
		writeBuiltin(t, svc, "wendyos-hello", payload, "pci 8086:272b\n")
		if card {
			writePCI(t, svc, "0000:01:00.0", "0x8086", "0x272b")
		}
		if err := installHello(t, svc, payload, false); err != nil {
			t.Fatal(err)
		}
		stream := enableStream(t, svc, "wendyos-hello")
		if !stream.completed || !slices.Contains(stream.phases, "removed the /data copy") {
			t.Errorf("card=%v: completed=%v phases=%v", card, stream.completed, stream.phases)
		}
	}
	svc := newTestDriverService(t, nil)
	writeBuiltin(t, svc, "wendyos-hello", driverImage(t, "a"), "pci 8086:272b\n")
	writeMarker(t, svc, "wendyos-hello")
	if stream := enableStream(t, svc, "wendyos-hello"); slices.Contains(stream.phases, "removed the /data copy") {
		t.Errorf("phases = %v: reported a removal with no /data copy", stream.phases)
	}
}

// A copy in an old kernel's bucket never loads on this one, so the running
// bundled driver must not be reloaded just to delete it.
func TestEnableBuiltinDriver_StaleCopyOtherKernelSkipsApply(t *testing.T) {
	svc := newTestDriverService(t, nil)
	activeBuiltin(t, svc, "wendyos-hello")
	stale := svc.rawPath("6.1.0-old", "wendyos-hello")
	writeTestFile(t, stale, "old")
	writeTestFile(t, svc.confPath("6.1.0-old", "wendyos-hello"), "wendyos_hello\n")
	args := argsApply(t, svc)
	stream := enableStream(t, svc, "wendyos-hello")
	if !stream.completed || stream.failed || stream.rebootRequired {
		t.Fatalf("completed=%v failed=%v reboot=%v msg=%q", stream.completed, stream.failed, stream.rebootRequired, stream.failMsg)
	}
	if hasFile(args) {
		t.Error("apply reloaded a bundled driver that was already active")
	}
	if hasFile(stale) || hasFile(svc.confPath("6.1.0-old", "wendyos-hello")) {
		t.Error("stale /data copy not removed")
	}
	if !slices.Contains(stream.phases, "removed the /data copy") || !slices.Contains(stream.phases, "already active") {
		t.Errorf("phases = %v", stream.phases)
	}
}

// receiptApply writes a fresh runtime receipt naming the modules it replaced.
func receiptApply(t *testing.T, svc *DriverService, name, replaced string) {
	t.Helper()
	state := filepath.Join(svc.activeStateDir, name)
	script := filepath.Join(t.TempDir(), "apply.sh")
	body := "#!/bin/sh\nmkdir -p '" + state + "'\nprintf '" + replaced + "' > '" + state + "/replaced-modules'\n" +
		"printf 'new\\n' > '" + state + "/generation'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	svc.applyScript = script
}

// The /data copy's module stays loaded unless the runtime says it replaced it,
// so the bundled one only runs after a reboot.
func TestEnableBuiltinDriver_RebootWhenDataCopyModuleStaysResident(t *testing.T) {
	for _, tc := range []struct {
		name     string
		resident bool
		receipt  bool
		want     bool
	}{
		{"resident", true, false, true},
		{"resident, replaced by the runtime", true, true, false},
		{"nothing loaded", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := driverImage(t, "a")
			svc := newTestDriverService(t, payload)
			writeBuiltin(t, svc, "wendyos-hello", payload, "pci 8086:272b\n")
			writePCI(t, svc, "0000:01:00.0", "0x8086", "0x272b")
			if err := installHello(t, svc, payload, false); err != nil {
				t.Fatal(err)
			}
			if tc.resident {
				svc.loadedModules = func() []string { return []string{"wendyos_hello"} }
			}
			if tc.receipt {
				receiptApply(t, svc, "wendyos-hello", "wendyos_hello\\n")
			}
			stream := enableStream(t, svc, "wendyos-hello")
			if !stream.completed || stream.failed || stream.rebootRequired != tc.want {
				t.Fatalf("completed=%v failed=%v reboot=%v msg=%q; want reboot=%v",
					stream.completed, stream.failed, stream.rebootRequired, stream.failMsg, tc.want)
			}
		})
	}
}

// With no card the refresh only unmerges the /data copy; its module stays
// loaded, as after RemoveDriver.
func TestEnableBuiltinDriver_NoCardRebootWhileDataCopyResident(t *testing.T) {
	for _, resident := range []bool{false, true} {
		payload := driverImage(t, "a")
		svc := newTestDriverService(t, payload)
		writeBuiltin(t, svc, "wendyos-hello", payload, "pci 8086:272b\n")
		if err := installHello(t, svc, payload, false); err != nil {
			t.Fatal(err)
		}
		if resident {
			svc.loadedModules = func() []string { return []string{"wendyos_hello"} }
		}
		stream := enableStream(t, svc, "wendyos-hello")
		if !stream.completed || stream.rebootRequired != resident {
			t.Errorf("resident=%v: completed=%v reboot=%v msg=%q", resident, stream.completed, stream.rebootRequired, stream.failMsg)
		}
	}
}

// ListDrivers is polled, so a broken bundled copy must not flood the journal.
func TestListDrivers_WarnsOncePerBrokenBuiltin(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	svc := newTestDriverService(t, nil)
	svc.logger = zap.New(core)
	writeBuiltin(t, svc, "bad-conf", driverImage(t, "a"), "bogus\n")
	writeBuiltin(t, svc, "no-raw", nil, "pci 8086:272b\n")
	// A fallback in use makes the listing consult the broken sidecar again.
	fallback := svc.rawPath(svc.unameR(), "bad-conf")
	writeTestFile(t, fallback, string(driverImage(t, "a")))
	if err := os.Link(fallback, fallback+".fallback"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := svc.ListDrivers(context.Background(), &agentpbv2.ListDriversRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"bad-conf", "no-raw"} {
		if n := logs.FilterField(zap.String("name", name)).Len(); n != 1 {
			t.Errorf("%s warned %d times, want once; logged %v", name, n, logs.All())
		}
	}
}

// Without a card, a copy that only exists for another kernel changes nothing
// merged, so the other add-ons must not be reloaded to delete it.
func TestEnableBuiltinDriver_NoCardStaleCopyOtherKernelSkipsApply(t *testing.T) {
	svc := newTestDriverService(t, nil)
	writeBuiltin(t, svc, "wendyos-hello", driverImage(t, "a"), "pci 8086:272b\n")
	stale := svc.rawPath("6.1.0-old", "wendyos-hello")
	writeTestFile(t, stale, "old")
	args := argsApply(t, svc)
	stream := enableStream(t, svc, "wendyos-hello")
	if !stream.completed || stream.failed || stream.rebootRequired {
		t.Fatalf("completed=%v failed=%v reboot=%v msg=%q", stream.completed, stream.failed, stream.rebootRequired, stream.failMsg)
	}
	if hasFile(args) {
		t.Error("apply ran although nothing changed in the merged set")
	}
	if hasFile(stale) {
		t.Error("stale /data copy not removed")
	}
}

// A /data copy that loads on the running kernel is merged now, so enabling
// must apply to swap it out even though the bundled driver is active.
func TestEnableBuiltinDriver_LoadedDataCopyForcesApply(t *testing.T) {
	svc := newTestDriverService(t, nil)
	activeBuiltin(t, svc, "wendyos-hello")
	writeTestFile(t, svc.rawPath(svc.unameR(), "wendyos-hello"), "copy")
	args := argsApply(t, svc)
	stream := enableStream(t, svc, "wendyos-hello")
	if !stream.completed || stream.failed {
		t.Fatalf("completed=%v failed=%v msg=%q", stream.completed, stream.failed, stream.failMsg)
	}
	if !hasFile(args) {
		t.Error("no apply ran; the merged /data copy stays active until reboot")
	}
}
