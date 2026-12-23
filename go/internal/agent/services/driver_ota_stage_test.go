package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const (
	stageRunningKernel = "9.9.9-running"
	stageOrigin        = "https://registry.test/images"
	stageDeviceType    = "dragonwing-iq-9075"
)

// fakeRegistry serves manifests and add-on images by URL and records every fetch.
type fakeRegistry struct {
	root    string
	probes  int
	files   map[string][]byte
	fetched []string
	onFetch map[string]func()
}

func (r *fakeRegistry) get(_ context.Context, url string) (io.ReadCloser, error) {
	r.fetched = append(r.fetched, url)
	if hook := r.onFetch[url]; hook != nil {
		hook()
	}
	b, ok := r.files[url]
	if !ok {
		return nil, fmt.Errorf("404 %s", url)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (r *fakeRegistry) putJSON(t *testing.T, url string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	r.files[url] = b
}

// publish lays out a registry under root ("" or "pr/N/") with one version that
// ships the given extensions, the way the publisher writes it.
func (r *fakeRegistry) publish(t *testing.T, root, version string, exts ...registryExtension) {
	t.Helper()
	r.publishBundling(t, root, version, nil, exts...)
}

// publishBundling is publish for an image that bundles builtins; nil leaves the
// field out, as releases from before bundling do.
func (r *fakeRegistry) publishBundling(t *testing.T, root, version string, builtins []string, exts ...registryExtension) {
	t.Helper()
	devPath := root + "manifests/" + stageDeviceType + ".json"
	r.putJSON(t, stageOrigin+"/"+root+"manifests/master.json", map[string]any{
		"devices": map[string]any{stageDeviceType: map[string]any{"manifest_path": devPath}},
	})
	entry := map[string]any{
		"ota_update_path": root + "images/" + version + "/os.wendy",
		"extensions":      exts,
	}
	for _, name := range builtins {
		writeBuiltin(t, &DriverService{builtinDir: filepath.Join(r.root, driverBuiltinDir)}, name, driverImage(t, "a"), "pci 8086:272b\n")
	}
	if builtins != nil {
		entry["builtin_drivers"] = builtins
	}
	r.putJSON(t, stageOrigin+"/"+devPath, map[string]any{
		"versions": map[string]any{version: entry},
	})
}

// newStagingDriverService runs kernel stageRunningKernel and reports newSlot as
// the kernel of the slot an update just wrote.
func newStagingDriverService(t *testing.T, newSlot string) (*DriverService, *fakeRegistry, *int) {
	t.Helper()
	svc := newTestDriverService(t, nil)
	svc.unameR = func() string { return stageRunningKernel }
	reg := &fakeRegistry{files: map[string][]byte{}}
	svc.httpGet = reg.get
	svc.registryOrigin = stageOrigin
	svc.deviceType = func() string { return stageDeviceType }
	reg.root = t.TempDir()
	if newSlot != "" {
		if err := os.MkdirAll(filepath.Join(reg.root, "usr/lib/modules", newSlot), 0755); err != nil {
			t.Fatal(err)
		}
	}
	return svc, reg, &reg.probes
}

func (r *fakeRegistry) run(s *DriverService, ctx context.Context, url string, report func(string)) error {
	gate, release, err := s.beginDriverUpdate(ctx, url, report)
	if err != nil {
		return err
	}
	defer release()
	if gate == nil {
		return nil
	}
	r.probes++
	return gate(ctx, r.root)
}

// installRunning puts an add-on image into the running kernel's bucket.
func installRunning(t *testing.T, svc *DriverService, name string, image []byte) {
	t.Helper()
	path := svc.rawPath(stageRunningKernel, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, image, 0o644); err != nil {
		t.Fatal(err)
	}
}

func helloRebuild(root, version string, image []byte) registryExtension {
	return registryExtension{
		Name:          "wendyos-hello",
		KernelVersion: testKernel,
		Path:          root + "images/" + version + "/wendyos-hello.raw",
		SHA256:        sha256Hex(image),
		ModulesLoad:   []string{"wendyos_hello"},
	}
}

func collect(lines *[]string) func(string) {
	return func(s string) { *lines = append(*lines, s) }
}

func TestStageForNewSlot_StagesPublishedRebuildForTheNewKernel(t *testing.T) {
	image := driverImage(t, "a") // pins testKernel, the new slot's kernel
	svc, reg, _ := newStagingDriverService(t, testKernel)
	installRunning(t, svc, "wendyos-hello", image)
	reg.publish(t, "", "0.23.0", helloRebuild("", "0.23.0", image))
	reg.files[stageOrigin+"/images/0.23.0/wendyos-hello.raw"] = image

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines))

	got, err := os.ReadFile(svc.rawPath(testKernel, "wendyos-hello"))
	if err != nil {
		t.Fatalf("rebuild not staged for the new kernel: %v (report %q)", err, lines)
	}
	if !bytes.Equal(got, image) {
		t.Error("staged image differs from the published rebuild")
	}
	if len(lines) == 0 || !strings.Contains(strings.Join(lines, "\n"), "wendyos-hello") {
		t.Errorf("report %q does not name the staged add-on", lines)
	}
}

// Most devices have no add-ons: they must not pay for mounting the new slot.
func TestStageForNewSlot_NoAddonsSkipsTheSlotProbe(t *testing.T) {
	svc, reg, probes := newStagingDriverService(t, testKernel)

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines))

	if *probes != 0 || len(reg.fetched) != 0 || len(lines) != 0 {
		t.Errorf("probes=%d fetched=%q report=%q, want nothing done", *probes, reg.fetched, lines)
	}
}

// An add-on that pins no kernel loads on any slot, so it needs no rebuild.
func TestStageForNewSlot_UnpinnedAddonSkipsTheSlotProbe(t *testing.T) {
	svc, reg, probes := newStagingDriverService(t, testKernel)
	path := svc.rawPath("", "nokernel")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join("testdata", "nokernel.raw"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}

	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", func(string) {})

	if *probes != 0 {
		t.Errorf("probed the new slot %d times for an unpinned add-on", *probes)
	}
}

func TestStageForNewSlot_SameKernelSkipsDownload(t *testing.T) {
	svc, reg, _ := newStagingDriverService(t, testKernel)
	svc.unameR = func() string { return testKernel }
	writeTestFile(t, svc.rawPath(testKernel, "wendyos-hello"), string(driverImage(t, "a")))

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines))

	if len(reg.fetched) > 1 || len(lines) != 0 {
		t.Errorf("fetched=%q report=%q, want no driver download: the kernel is unchanged", reg.fetched, lines)
	}
}

// `wendy os update` stages before the install; the agent must not redo it.
func TestStageForNewSlot_AlreadyStagedSkipsDownload(t *testing.T) {
	image := driverImage(t, "a")
	svc, reg, _ := newStagingDriverService(t, testKernel)
	installRunning(t, svc, "wendyos-hello", image)
	staged := svc.rawPath(testKernel, "wendyos-hello")
	if err := os.MkdirAll(filepath.Dir(staged), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, image, 0o644); err != nil {
		t.Fatal(err)
	}

	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", func(string) {})

	if len(reg.fetched) > 1 {
		t.Errorf("fetched %q, want metadata only: the rebuild is already staged", reg.fetched)
	}
}

func TestStageForNewSlot_ReportsAnAddonWithNoRebuild(t *testing.T) {
	svc, reg, _ := newStagingDriverService(t, testKernel)
	installRunning(t, svc, "wendyos-hello", driverImage(t, "a"))
	reg.publish(t, "", "0.23.0") // the release ships no rebuild

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines))

	if _, err := os.Stat(svc.rawPath(testKernel, "wendyos-hello")); !os.IsNotExist(err) {
		t.Errorf("something was staged without a published rebuild: %v", err)
	}
	report := strings.Join(lines, "\n")
	if !strings.Contains(report, "wendyos-hello") || !strings.Contains(report, testKernel) {
		t.Errorf("report %q must name the add-on and the kernel it will be missing on", lines)
	}
}

func TestStageForNewSlot_ReportsAnUnknownNewKernel(t *testing.T) {
	svc, reg, _ := newStagingDriverService(t, "")

	installRunning(t, svc, "wendyos-hello", driverImage(t, "a"))

	var lines []string
	if err := reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines)); err == nil || len(reg.fetched) > 1 {
		t.Fatal("accepted an unreadable target")
	}
}

// A pull request's rebuilds are published only beside its own image.
func TestStageForNewSlot_PRArtifactUsesThePRManifest(t *testing.T) {
	image := driverImage(t, "a")
	svc, reg, _ := newStagingDriverService(t, testKernel)
	installRunning(t, svc, "wendyos-hello", image)
	reg.publish(t, "pr/392/", "pr-392", helloRebuild("pr/392/", "pr-392", image))
	reg.files[stageOrigin+"/pr/392/images/pr-392/wendyos-hello.raw"] = image

	reg.run(svc, context.Background(), stageOrigin+"/pr/392/images/pr-392/os.wendy", func(string) {})

	if _, err := os.Stat(svc.rawPath(testKernel, "wendyos-hello")); err != nil {
		t.Errorf("PR rebuild not staged: %v (fetched %q)", err, reg.fetched)
	}
}

// A failed stage must never leave a copy that would merge on the new slot.
func TestStageForNewSlot_DigestMismatchStagesNothing(t *testing.T) {
	image := driverImage(t, "a")
	svc, reg, _ := newStagingDriverService(t, testKernel)
	installRunning(t, svc, "wendyos-hello", image)
	bad := helloRebuild("", "0.23.0", image)
	bad.SHA256 = strings.Repeat("0", 64)
	reg.publish(t, "", "0.23.0", bad)
	reg.files[stageOrigin+"/images/0.23.0/wendyos-hello.raw"] = image

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines))

	if _, err := os.Stat(svc.rawPath(testKernel, "wendyos-hello")); !os.IsNotExist(err) {
		t.Errorf("a rebuild that failed verification was staged: %v", err)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "sha256") {
		t.Errorf("report %q hides the verification failure", lines)
	}
}

func TestPickRebuild_PrefersTheArtifactsOwnVersion(t *testing.T) {
	versions := map[string]registryVersion{
		"0.23.0": {OTAUpdatePath: "images/0.23.0/os.wendy", NVMEOTAUpdatePath: "images/0.23.0/os-nvme.wendy", Extensions: []registryExtension{
			{Name: "wendyos-hello", KernelVersion: "k1", SHA256: "new"},
			{Name: "wendyos-hello", KernelVersion: "k2", SHA256: "other-kernel"},
		}},
	}
	// Same add-on and kernel in many other versions: a pick that ignored the
	// artifact would land on one of these whatever order the map iterates in.
	for i := 0; i < 20; i++ {
		v := fmt.Sprintf("nightly-%02d", i)
		versions[v] = registryVersion{OTAUpdatePath: "images/" + v + "/os.wendy", Extensions: []registryExtension{
			{Name: "wendyos-hello", KernelVersion: "k1", SHA256: "decoy-" + v},
		}}
	}
	dm := &registryDevice{Versions: versions}
	for _, artifact := range []string{"images/0.23.0/os.wendy", "images/0.23.0/os-nvme.wendy"} {
		got, n := pickRebuild(dm, "wendyos-hello", "k1", artifact)
		if n != 1 || got.SHA256 != "new" {
			t.Fatalf("artifact %s: got %+v (%d matches); want the one 0.23.0 rebuild for k1", artifact, got, n)
		}
	}
	if _, n := pickRebuild(dm, "wendyos-hello", "k3", "images/0.23.0/os.wendy"); n != 0 {
		t.Error("matched a rebuild for a kernel nothing was published for")
	}
	if _, n := pickRebuild(dm, "intel-be202", "k1", "images/0.23.0/os.wendy"); n != 0 {
		t.Error("matched a rebuild of another add-on")
	}
}

// Two entries for one add-on and kernel leave no single right answer; the CLI
// refuses the same manifest.
func TestStageForNewSlot_RefusesDuplicateRebuilds(t *testing.T) {
	image := driverImage(t, "a")
	svc, reg, _ := newStagingDriverService(t, testKernel)
	installRunning(t, svc, "wendyos-hello", image)
	twin := helloRebuild("", "0.23.0", image)
	twin.Path = "images/0.23.0/wendyos-hello-again.raw"
	reg.publish(t, "", "0.23.0", helloRebuild("", "0.23.0", image), twin)
	reg.files[stageOrigin+"/images/0.23.0/wendyos-hello.raw"] = image
	reg.files[stageOrigin+"/images/0.23.0/wendyos-hello-again.raw"] = image

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines))

	if _, err := os.Stat(svc.rawPath(testKernel, "wendyos-hello")); !os.IsNotExist(err) {
		t.Errorf("staged one of two conflicting rebuilds: %v", err)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "2 rebuilds") {
		t.Errorf("report %q does not say the manifest is ambiguous", lines)
	}
}

// A signed or generation-pinned link to a published artifact is still that
// artifact.
func TestStageForNewSlot_ArtifactLinkWithAQueryStillMatches(t *testing.T) {
	image := driverImage(t, "a")
	svc, reg, _ := newStagingDriverService(t, testKernel)
	installRunning(t, svc, "wendyos-hello", image)
	reg.publish(t, "", "0.23.0", helloRebuild("", "0.23.0", image))
	reg.files[stageOrigin+"/images/0.23.0/wendyos-hello.raw"] = image

	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy?generation=17", func(string) {})

	if _, err := os.Stat(svc.rawPath(testKernel, "wendyos-hello")); err != nil {
		t.Errorf("rebuild not staged for a query-string link: %v (fetched %q)", err, reg.fetched)
	}
}

// An unreadable store is a storage fault, not an operator removing the add-on.
func TestStageForNewSlot_StoreReadErrorIsNotReportedAsRemoval(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 directory")
	}
	image := driverImage(t, "a")
	svc, reg, _ := newStagingDriverService(t, testKernel)
	installRunning(t, svc, "wendyos-hello", image)
	reg.publish(t, "", "0.23.0", helloRebuild("", "0.23.0", image))
	rawURL := stageOrigin + "/images/0.23.0/wendyos-hello.raw"
	reg.files[rawURL] = image
	bucket := filepath.Dir(svc.rawPath(stageRunningKernel, "wendyos-hello"))
	reg.onFetch = map[string]func(){rawURL: func() {
		if err := os.Chmod(bucket, 0); err != nil {
			t.Fatal(err)
		}
	}}
	t.Cleanup(func() { _ = os.Chmod(bucket, 0o755) })

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines))

	report := strings.Join(lines, "\n")
	if strings.Contains(report, "no longer installed") || !strings.Contains(report, "driver store") {
		t.Errorf("report %q must name the store read failure, not a removal", lines)
	}
}

// A file the CLI serves from a laptop names no release: nothing to look up, and
// the device may well be offline, so no request may be made.
func TestStageForNewSlot_ArtifactOutsideTheRegistryFetchesNothing(t *testing.T) {
	svc, reg, _ := newStagingDriverService(t, testKernel)
	installRunning(t, svc, "wendyos-hello", driverImage(t, "a"))

	var lines []string
	reg.run(svc, context.Background(), "http://192.168.1.5:8000/os.wendy", collect(&lines))

	if len(reg.fetched) != 0 {
		t.Errorf("fetched %q for an artifact outside the registry", reg.fetched)
	}
	if report := strings.Join(lines, "\n"); !strings.Contains(report, "wendyos-hello") || !strings.Contains(report, "registry") {
		t.Errorf("report %q must name the add-on and say the update is not from the registry", lines)
	}
}

// "No rebuild published" would be false here: the release is just unknown.
func TestStageForNewSlot_RegistryArtifactMissingFromTheManifest(t *testing.T) {
	image := driverImage(t, "a")
	svc, reg, _ := newStagingDriverService(t, testKernel)
	installRunning(t, svc, "wendyos-hello", image)
	reg.publish(t, "", "0.23.0", helloRebuild("", "0.23.0", image))

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.19.0/os.wendy", collect(&lines))

	report := strings.Join(lines, "\n")
	if strings.Contains(report, "no rebuild published") || !strings.Contains(report, "not listed") {
		t.Errorf("report %q must say the update is not listed in the manifest", lines)
	}
}

// An unreadable add-on's kernel is unknown, so it is covered too; one add-on
// with no rebuild must not stop the others.
func TestStageForNewSlot_StagesWhatItCanAndReportsTheRest(t *testing.T) {
	image := driverImage(t, "a")
	svc, reg, _ := newStagingDriverService(t, testKernel)
	installRunning(t, svc, "acme-nic", []byte("not a squashfs image"))
	installRunning(t, svc, "wendyos-hello", []byte("not a squashfs image either"))
	reg.publish(t, "", "0.23.0", helloRebuild("", "0.23.0", image))
	reg.files[stageOrigin+"/images/0.23.0/wendyos-hello.raw"] = image

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines))

	if _, err := os.Stat(svc.rawPath(testKernel, "wendyos-hello")); err != nil {
		t.Errorf("the unreadable add-on's rebuild was not staged: %v (report %q)", err, lines)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "acme-nic") {
		t.Errorf("report %q does not name the add-on with no rebuild", lines)
	}
}

// The operator removed the add-on while its rebuild downloaded: it must not
// come back on the new slot.
func TestStageForNewSlot_AddonRemovedMeanwhileIsNotStaged(t *testing.T) {
	image := driverImage(t, "a")
	svc, reg, _ := newStagingDriverService(t, testKernel)
	installRunning(t, svc, "wendyos-hello", image)
	reg.publish(t, "", "0.23.0", helloRebuild("", "0.23.0", image))
	rawURL := stageOrigin + "/images/0.23.0/wendyos-hello.raw"
	reg.files[rawURL] = image
	reg.onFetch = map[string]func(){rawURL: func() {
		if err := os.Remove(svc.rawPath(stageRunningKernel, "wendyos-hello")); err != nil {
			t.Fatal(err)
		}
	}}

	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", func(string) {})

	if _, err := os.Stat(svc.rawPath(testKernel, "wendyos-hello")); !os.IsNotExist(err) {
		t.Errorf("a removed add-on was staged for the new slot: %v", err)
	}
}

// Staging outlives the client, so the device journal is the only record left.
func TestStageForNewSlot_LogsWhatItCouldNotStage(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	svc, reg, _ := newStagingDriverService(t, testKernel)
	svc.logger = zap.New(core)
	installRunning(t, svc, "wendyos-hello", driverImage(t, "a"))
	reg.publish(t, "", "0.23.0") // no rebuild

	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", func(string) {})

	if logs.FilterMessageSnippet("wendyos-hello").Len() == 0 && logs.FilterField(zap.String("name", "wendyos-hello")).Len() == 0 {
		t.Errorf("no warning names the add-on that was not staged; logged %v", logs.All())
	}
}

// Without these defaults the agent would silently stage nothing on a device.
func TestNewDriverService_WiresSlotStaging(t *testing.T) {
	svc := NewDriverService(nil)
	if svc.registryOrigin != agentReleaseOrigin || svc.deviceType == nil {
		t.Fatalf("origin=%q deviceType set=%v", svc.registryOrigin, svc.deviceType != nil)
	}
}

// Staging one add-on must not prune the old bucket holding another's only copy
// before that one is staged too.
func TestStageForNewSlot_PruningWaitsForTheWholePass(t *testing.T) {
	hello := driverImage(t, "a")
	nokernel, err := os.ReadFile(filepath.Join("testdata", "nokernel.raw"))
	if err != nil {
		t.Fatal(err)
	}
	svc, reg, _ := newStagingDriverService(t, testKernel)
	installRunning(t, svc, "wendyos-hello", hello)
	// nokernel's only copy is unreadable and sits in an old kernel's bucket; a
	// newer bucket left by an earlier, aborted update outranks it for keeping.
	old, leftover := svc.rawPath("5.0.0-old", "nokernel"), svc.rawPath("5.5.0-leftover", "stray")
	for _, p := range []string{old, leftover} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(old, []byte("unreadable"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leftover, []byte("unreadable"), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Dir(old), past, past); err != nil {
		t.Fatal(err)
	}
	reg.publish(t, "", "0.23.0",
		helloRebuild("", "0.23.0", hello),
		registryExtension{Name: "nokernel", KernelVersion: testKernel, Path: "images/0.23.0/nokernel.raw", SHA256: sha256Hex(nokernel)})
	reg.files[stageOrigin+"/images/0.23.0/wendyos-hello.raw"] = hello
	reg.files[stageOrigin+"/images/0.23.0/nokernel.raw"] = nokernel

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines))

	if report := strings.Join(lines, "\n"); strings.Contains(report, "no longer installed") {
		t.Errorf("an add-on nobody removed was refused: %q", lines)
	}
	if _, err := os.Stat(svc.rawPath("", "nokernel")); err != nil {
		t.Errorf("nokernel's rebuild was not staged: %v (report %q)", err, lines)
	}
}

// activeBuiltin bundles name in the image and makes it the running driver of a
// present card, as ListDrivers would report it active.
func activeBuiltin(t *testing.T, svc *DriverService, name string) {
	t.Helper()
	writeBuiltin(t, svc, name, driverImage(t, "a"), "pci 8086:272b\n")
	writePCI(t, svc, "0000:01:00.0", "0x8086", "0x272b")
	if err := os.MkdirAll(filepath.Join(svc.privatePayloadDir, name), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(svc.activeStateDir, name, "files"), "")
	writeTestFile(t, filepath.Join(svc.bakedModulesDir, name+".conf"), "wendyos_hello\n")
	svc.loadedModules = func() []string { return []string{"wendyos_hello"} }
}

// An image from before bundling would boot with no driver for the card.
func TestStageForNewSlot_StagesInUseBuiltinWhenTargetLacksIt(t *testing.T) {
	image := driverImage(t, "a")
	svc, reg, _ := newStagingDriverService(t, testKernel)
	activeBuiltin(t, svc, "wendyos-hello")
	reg.publish(t, "", "0.23.0", helloRebuild("", "0.23.0", image))
	reg.files[stageOrigin+"/images/0.23.0/wendyos-hello.raw"] = image

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines))

	if _, err := os.Stat(svc.rawPath(testKernel, "wendyos-hello")); err != nil {
		t.Fatalf("the bundled driver's rebuild was not staged: %v (report %q)", err, lines)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "staged driver add-on wendyos-hello") {
		t.Errorf("report %q does not name the staged add-on", lines)
	}
}

// In use means linked at boot (enabled, card present, not overridden): a copy
// whose modules happen to be unloaded still drives the card after a reboot.
func TestStageForNewSlot_StagesInactiveBuiltinWithCard(t *testing.T) {
	image := driverImage(t, "a")
	svc, reg, _ := newStagingDriverService(t, testKernel)
	activeBuiltin(t, svc, "wendyos-hello")
	svc.loadedModules = func() []string { return nil }
	reg.publish(t, "", "0.23.0", helloRebuild("", "0.23.0", image))
	reg.files[stageOrigin+"/images/0.23.0/wendyos-hello.raw"] = image

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines))

	if !hasFile(svc.rawPath(testKernel, "wendyos-hello")) {
		t.Fatalf("an inactive bundled copy with its card was not staged (report %q)", lines)
	}
}

func TestStageForNewSlot_SkipsBuiltinBundledByTarget(t *testing.T) {
	image := driverImage(t, "a")
	svc, reg, _ := newStagingDriverService(t, testKernel)
	activeBuiltin(t, svc, "wendyos-hello")
	reg.publishBundling(t, "", "0.23.0", []string{"wendyos-hello"}, helloRebuild("", "0.23.0", image))
	rawURL := stageOrigin + "/images/0.23.0/wendyos-hello.raw"
	reg.files[rawURL] = image

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines))

	if slices.Contains(reg.fetched, rawURL) || hasFile(svc.rawPath(testKernel, "wendyos-hello")) {
		t.Errorf("fetched %q: staged a rebuild the new image already bundles", reg.fetched)
	}
	if len(lines) != 0 {
		t.Errorf("report %q, want nothing: the new image brings its own copy", lines)
	}
}

func TestStageForNewSlot_IgnoresBuiltinWithoutCard(t *testing.T) {
	svc, reg, probes := newStagingDriverService(t, testKernel)
	activeBuiltin(t, svc, "wendyos-hello")
	if err := os.RemoveAll(svc.pciDevicesDir); err != nil {
		t.Fatal(err)
	}
	reg.publish(t, "", "0.23.0", helloRebuild("", "0.23.0", driverImage(t, "a")))

	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", func(string) {})

	if *probes != 0 || len(reg.fetched) != 0 {
		t.Errorf("probes=%d fetched=%q, want nothing: no card uses the bundled copy", *probes, reg.fetched)
	}
}

func TestStageForNewSlot_IgnoresDisabledBuiltin(t *testing.T) {
	svc, reg, probes := newStagingDriverService(t, testKernel)
	activeBuiltin(t, svc, "wendyos-hello")
	writeMarker(t, svc, "wendyos-hello")
	reg.publish(t, "", "0.23.0", helloRebuild("", "0.23.0", driverImage(t, "a")))

	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", func(string) {})

	if *probes != 0 || len(reg.fetched) != 0 {
		t.Errorf("probes=%d fetched=%q, want nothing: the operator removed the driver", *probes, reg.fetched)
	}
}

// A /data copy is the operator's pick; staging the bundled one instead would
// swap their version on the new slot.
func TestStageForNewSlot_StagesDataCopyEvenWhenTargetBundlesIt(t *testing.T) {
	image := driverImage(t, "a")
	svc, reg, _ := newStagingDriverService(t, testKernel)
	activeBuiltin(t, svc, "wendyos-hello")
	installRunning(t, svc, "wendyos-hello", image)
	reg.publishBundling(t, "", "0.23.0", []string{"wendyos-hello"}, helloRebuild("", "0.23.0", image))
	reg.files[stageOrigin+"/images/0.23.0/wendyos-hello.raw"] = image

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines))

	if _, err := os.Stat(svc.rawPath(testKernel, "wendyos-hello")); err != nil {
		t.Errorf("the /data copy's rebuild was not staged: %v (report %q)", err, lines)
	}
}

// The operator removed the bundled driver while its rebuild downloaded: the
// rebuild must not bring it back on the new slot.
func TestStageForNewSlot_BuiltinDisabledMeanwhileIsNotStaged(t *testing.T) {
	image := driverImage(t, "a")
	svc, reg, _ := newStagingDriverService(t, testKernel)
	activeBuiltin(t, svc, "wendyos-hello")
	reg.publish(t, "", "0.23.0", helloRebuild("", "0.23.0", image))
	rawURL := stageOrigin + "/images/0.23.0/wendyos-hello.raw"
	reg.files[rawURL] = image
	reg.onFetch = map[string]func(){rawURL: func() { writeMarker(t, svc, "wendyos-hello") }}

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines))

	if !slices.Contains(reg.fetched, rawURL) {
		t.Fatalf("fetched %q: the rebuild download never started", reg.fetched)
	}
	if hasFile(svc.rawPath(testKernel, "wendyos-hello")) {
		t.Errorf("a removed bundled driver was staged for the new slot (report %q)", lines)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "bundled copy of driver \"wendyos-hello\" is disabled") {
		t.Errorf("report %q does not say the bundled copy was disabled", lines)
	}
}

// Kernel strings often survive a release, so a downgrade to an image without
// the bundled copy can keep the running kernel and still lose the driver.
func TestStageForNewSlot_StagesInUseBuiltinOnSameKernel(t *testing.T) {
	image := driverImage(t, "private") // pins testKernel
	svc, reg, _ := newStagingDriverService(t, testKernel)
	svc.unameR = func() string { return testKernel }
	activeBuiltin(t, svc, "wendyos-hello")
	applied := argsApply(t, svc)
	reg.publish(t, "", "0.19.0", helloRebuild("", "0.19.0", image))
	reg.files[stageOrigin+"/images/0.19.0/wendyos-hello.raw"] = image

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.19.0/os.wendy", collect(&lines))

	if _, err := os.Stat(svc.rawPath(testKernel, "wendyos-hello")); err != nil {
		t.Fatalf("the bundled driver's rebuild was not staged: %v (report %q)", err, lines)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "staged driver add-on wendyos-hello") {
		t.Errorf("report %q does not name the staged add-on", lines)
	}
	if hasFile(applied) {
		t.Error("staging ran an apply: the running system must stay on the bundled copy until the reboot")
	}
}

// A /data copy left in an old kernel's bucket makes the name an operator pick,
// even while the bundled copy is the one running.
func TestStageForNewSlot_StaleDataCopyBeatsInUseBuiltin(t *testing.T) {
	image := driverImage(t, "a")
	svc, reg, _ := newStagingDriverService(t, testKernel)
	activeBuiltin(t, svc, "wendyos-hello")
	stale := svc.rawPath("5.0.0-old", "wendyos-hello")
	writeTestFile(t, stale, string(image))
	reg.publishBundling(t, "", "0.23.0", []string{"wendyos-hello"}, helloRebuild("", "0.23.0", image))
	rawURL := stageOrigin + "/images/0.23.0/wendyos-hello.raw"
	reg.files[rawURL] = image

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines))

	if _, err := os.Stat(svc.rawPath(testKernel, "wendyos-hello")); err != nil {
		t.Errorf("the /data copy's rebuild was not staged: %v (report %q)", err, lines)
	}
	n := 0
	for _, u := range reg.fetched {
		if u == rawURL {
			n++
		}
	}
	if n != 1 {
		t.Errorf("rebuild fetched %d times, want once (fetched %q)", n, reg.fetched)
	}
}

// A copy left in an old kernel's bucket does not load on this kernel, so on a
// same-kernel update the bundled copy in use still needs its rebuild.
func TestStageForNewSlot_StaleDataCopyOnSameKernelKeepsInUseBuiltin(t *testing.T) {
	image := driverImage(t, "private") // pins testKernel
	svc, reg, _ := newStagingDriverService(t, testKernel)
	svc.unameR = func() string { return testKernel }
	activeBuiltin(t, svc, "wendyos-hello")
	applied := argsApply(t, svc)
	writeTestFile(t, svc.rawPath("5.0.0-old", "wendyos-hello"), string(image))
	reg.publish(t, "", "0.19.0", helloRebuild("", "0.19.0", image))
	reg.files[stageOrigin+"/images/0.19.0/wendyos-hello.raw"] = image

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.19.0/os.wendy", collect(&lines))

	if _, err := os.Stat(svc.rawPath(testKernel, "wendyos-hello")); err != nil {
		t.Fatalf("the bundled driver's rebuild was not staged: %v (report %q)", err, lines)
	}
	if hasFile(applied) {
		t.Error("staging ran an apply: the running system must stay on the bundled copy until the reboot")
	}
}

// With no rebuild for a /data copy the target bundles, the agent says what the
// CLI pre-flight says rather than reporting a loss.
func TestStageForNewSlot_DataCopyWithoutRebuildUsesTheBundledCopy(t *testing.T) {
	svc, reg, _ := newStagingDriverService(t, testKernel)
	installRunning(t, svc, "wendyos-hello", driverImage(t, "a"))
	writePCI(t, svc, "card", "0x8086", "0x272b")
	reg.publishBundling(t, "", "0.23.0", []string{"wendyos-hello"}) // no rebuild

	var lines []string
	reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", collect(&lines))

	report := strings.Join(lines, "\n")
	if strings.Contains(report, "not staged") || !strings.Contains(report, "wendyos-hello: no rebuild published; the image's bundled copy will be used") {
		t.Errorf("report %q, want the bundled copy named as the replacement", lines)
	}
}

// Local images are checked against the mounted filesystem.
func TestStageForNewSlot_BundledOutsideTheRegistryRefuses(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	svc, reg, _ := newStagingDriverService(t, testKernel)
	svc.logger = zap.New(core)
	activeBuiltin(t, svc, "wendyos-hello")
	installRunning(t, svc, "acme-nic", []byte("not a squashfs image"))

	var lines []string
	reg.run(svc, context.Background(), "http://192.168.1.5:8000/os.wendy", collect(&lines))

	report := strings.Join(lines, "\n")
	if !strings.Contains(report, "wendyos-hello") {
		t.Errorf("report %q omits the bundled copy", lines)
	}
	if !strings.Contains(report, "acme-nic") || !strings.Contains(report, "registry") {
		t.Errorf("report %q must still name the /data copy that was not staged", lines)
	}
	if logs.FilterField(zap.String("name", "wendyos-hello")).Len() == 0 {
		t.Errorf("the journal does not name the bundled copy; logged %v", logs.All())
	}
	if len(reg.fetched) != 0 {
		t.Errorf("fetched %q for an artifact outside the registry", reg.fetched)
	}
}

func TestDriverGateBrokenFileMasksBundle(t *testing.T) {
	for _, bundle := range []bool{false, true} {
		svc, reg, _ := newStagingDriverService(t, testKernel)
		const name = "wendyos-hello"
		activeBuiltin(t, svc, name)
		dst := svc.rawPath(testKernel, name)
		writeTestFile(t, dst, "")
		if bundle {
			writeBuiltin(t, &DriverService{builtinDir: filepath.Join(reg.root, driverBuiltinDir)}, name, driverImage(t, "a"), "pci 8086:272b\n")
		}
		if err := reg.run(svc, context.Background(), "http://localhost/image", func(line string) { t.Log(line) }); err == nil {
			t.Fatal("corrupt override accepted")
		}
		image := driverImage(t, "a")
		reg.publish(t, "", "0.23.0", helloRebuild("", "0.23.0", image))
		reg.files[stageOrigin+"/images/0.23.0/wendyos-hello.raw"] = image
		if err := reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", func(line string) { t.Log(line) }); err != nil {
			t.Fatal(err)
		}
		if kernel, ok := imageKernel(dst, name); !ok || kernel != testKernel {
			t.Fatal("override not repaired")
		}
	}
}

func TestDriverGateDuplicateSameKernel(t *testing.T) {
	svc, reg, _ := newStagingDriverService(t, testKernel)
	svc.unameR = func() string { return testKernel }
	activeBuiltin(t, svc, "wendyos-hello")
	e := helloRebuild("", "0.23.0", driverImage(t, "a"))
	reg.publish(t, "", "0.23.0", e, e)
	if err := reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", func(line string) { t.Log(line) }); err == nil || !strings.Contains(err.Error(), "2 rebuilds") {
		t.Fatalf("unexpected verdict: %v", err)
	}
}

func TestDriverGatePreflightAndActivation(t *testing.T) {
	const name = "wendyos-hello"
	const url = stageOrigin + "/images/0.23.0/os.wendy"
	svc, reg, _ := newStagingDriverService(t, testKernel)
	image := driverImage(t, "a")
	installRunning(t, svc, name, image)
	e := helloRebuild("", "0.23.0", image)
	reg.publish(t, "", "0.23.0", e, e)
	gate, release, err := svc.beginDriverUpdate(context.Background(), url, func(string) {})
	if err == nil || gate != nil || release != nil {
		t.Fatal("duplicate metadata must refuse before installation")
	}
	reg.publish(t, "", "0.23.0", e)
	reg.files[stageOrigin+"/"+e.Path] = image
	gate, release, err = svc.beginDriverUpdate(context.Background(), url, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if !fileExists(svc.rawPath(testKernel, name)) {
		t.Fatal("replacement absent before installation")
	}
	if svc.beginDriverChange() {
		svc.ota.RUnlock()
		t.Fatal("store not reserved")
	}
	if err := os.Mkdir(filepath.Join(reg.root, "usr/lib/modules", "second-kernel"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := gate(context.Background(), reg.root); err == nil {
		t.Fatal("ambiguous on-disk kernel accepted")
	}
}
func TestDriverGateRepairCorruptTarget(t *testing.T) {
	svc, reg, _ := newStagingDriverService(t, testKernel)
	const name = "wendyos-hello"
	image := driverImage(t, "a")
	installRunning(t, svc, name, image)
	dst := svc.rawPath(testKernel, name)
	writeTestFile(t, dst, "")
	e := helloRebuild("", "0.23.0", image)
	reg.publish(t, "", "0.23.0", e)
	reg.files[stageOrigin+"/"+e.Path] = image
	if err := reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", func(string) {}); err != nil {
		t.Fatal(err)
	}
	if kernel, ok := imageKernel(dst, name); !ok || kernel != testKernel {
		t.Fatal("invalid target was skipped")
	}
}

func TestLegacyUpdaterKeepsPreflightWithoutGate(t *testing.T) {
	s, reg, _ := newStagingDriverService(t, testKernel)
	s.supportsDriverGate = func(context.Context) (bool, error) { return false, nil }
	const name = "wendyos-hello"
	image := driverImage(t, "a")
	installRunning(t, s, name, image)
	e := helloRebuild("", "0.23.0", image)
	reg.publish(t, "", "0.23.0", e)
	const url = stageOrigin + "/images/0.23.0/os.wendy"
	var lines []string
	if err := reg.run(s, context.Background(), url, collect(&lines)); err == nil {
		t.Fatal("legacy updater ignored a failed driver download")
	}
	reg.files[stageOrigin+"/"+e.Path] = image
	if err := reg.run(s, context.Background(), url, collect(&lines)); err != nil {
		t.Fatal(err)
	}
	if reg.probes != 0 || !fileExists(s.rawPath(testKernel, name)) || !strings.Contains(strings.Join(lines, " "), "preflight checks only") {
		t.Fatalf("expected staging and warning without slot inspection, probes=%d report=%v", reg.probes, lines)
	}
}

func TestDriverGatePreservesOriginDuringFailedSameKernelUpdate(t *testing.T) {
	const name = "wendyos-hello"
	svc, reg, _ := newStagingDriverService(t, testKernel)
	svc.unameR = func() string { return testKernel }
	activeBuiltin(t, svc, name)
	image := driverImage(t, "private")
	e := helloRebuild("", "0.23.0", image)
	reg.publish(t, "", "0.23.0", e)
	reg.files[stageOrigin+"/"+e.Path] = image
	gate, release, err := svc.beginDriverUpdate(context.Background(), stageOrigin+"/images/0.23.0/os.wendy", func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if svc.shadowedByData(name) {
		t.Fatal("staging displaced active builtin")
	}
	// The actual image has a broken bundle which would hide the fallback.
	writeTestFile(t, filepath.Join(reg.root, "usr/lib/wendyos/driver-fallback-v1"), "")
	writeBuiltin(t, &DriverService{builtinDir: filepath.Join(reg.root, driverBuiltinDir)}, name, []byte{}, "pci 8086:272b\n")
	if err := gate(context.Background(), reg.root); err == nil {
		t.Fatal("accepted unusable target builtin")
	}
	if svc.shadowedByData(name) {
		t.Fatal("failed install displaced active builtin")
	}
}

// The manifest promises a bundle, so the fallback is only staged by the gate itself.
func TestDriverGateChecksFallbackStagedForBrokenBundle(t *testing.T) {
	const name = "wendyos-hello"
	for _, tc := range []struct {
		label, sidecar string
		raw            []byte
		approve        bool
	}{
		{"malformed sidecar", "garbage\n", driverImage(t, "a"), true},
		{"other card", "pci ffff:fffe\n", driverImage(t, "a"), false},
		{"unreadable image", "pci 8086:272b\n", []byte{}, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			svc, reg, _ := newStagingDriverService(t, testKernel)
			svc.unameR = func() string { return testKernel }
			activeBuiltin(t, svc, name)
			image := driverImage(t, "private")
			e := helloRebuild("", "0.23.0", image)
			reg.publishBundling(t, "", "0.23.0", []string{name}, e)
			reg.files[stageOrigin+"/"+e.Path] = image
			writeTestFile(t, filepath.Join(reg.root, "usr/lib/wendyos/driver-fallback-v1"), "")
			writeBuiltin(t, &DriverService{builtinDir: filepath.Join(reg.root, driverBuiltinDir)}, name, tc.raw, tc.sidecar)

			err := reg.run(svc, context.Background(), stageOrigin+"/images/0.23.0/os.wendy", func(string) {})
			if (err == nil) != tc.approve {
				t.Fatalf("approve=%v, got %v", tc.approve, err)
			}
			if svc.shadowedByData(name) {
				t.Fatal("staging displaced the running bundled driver")
			}
		})
	}
}

// Boot links the fallback when the running image's own bundle is malformed.
func TestHiddenFallbackFollowsBootScript(t *testing.T) {
	const name = "wendyos-hello"
	for _, tc := range []struct {
		label, sidecar   string
		disabled, hidden bool
	}{
		{"valid", "pci 8086:272b\n", false, true},
		{"card not enumerated yet", "pci ffff:fffe\n", false, true},
		{"malformed", "garbage\n", false, false},
		{"malformed but disabled", "garbage\n", true, true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			svc, _, _ := newStagingDriverService(t, testKernel)
			writeBuiltin(t, svc, name, driverImage(t, "a"), tc.sidecar)
			if tc.disabled {
				writeMarker(t, svc, name)
			}
			path := svc.rawPath(svc.unameR(), name)
			installRunning(t, svc, name, driverImage(t, "a"))
			if err := os.Link(path, path+".fallback"); err != nil {
				t.Fatal(err)
			}
			if got := svc.hiddenFallback(path, name); got != tc.hidden {
				t.Fatalf("hidden = %v, want %v", got, tc.hidden)
			}
		})
	}
}

func TestDriverGateFallbackRequiresOwnModuleList(t *testing.T) {
	const name = "wendyos-hello"
	svc, reg, _ := newStagingDriverService(t, testKernel)
	svc.unameR = func() string { return testKernel }
	activeBuiltin(t, svc, name)
	image := driverImage(t, "private")
	e := helloRebuild("", "0.23.0", image)
	e.ModulesLoad = append(e.ModulesLoad, "extra")
	writeTestFile(t, filepath.Join(svc.bakedModulesDir, name+".conf"), "wendyos_hello\nextra\n")
	reg.files[stageOrigin+"/"+e.Path] = image
	if err := svc.stageRebuild(context.Background(), e, true); err == nil || !strings.Contains(err.Error(), "self-describing") {
		t.Fatalf("fallback relied on the running slot's module list: %v", err)
	}
}

func TestLegacyUpdaterPreservesRunningBundle(t *testing.T) {
	const name = "wendyos-hello"
	s, reg, _ := newStagingDriverService(t, testKernel)
	s.unameR = func() string { return testKernel }
	s.supportsDriverGate = func(context.Context) (bool, error) { return false, nil }
	s.fallbackSupported = false
	activeBuiltin(t, s, name)
	image := driverImage(t, "private")
	e := helloRebuild("", "0.23.0", image)
	reg.publish(t, "", "0.23.0", e)
	reg.files[stageOrigin+"/"+e.Path] = image
	const url = stageOrigin + "/images/0.23.0/os.wendy"
	var lines []string
	if err := reg.run(s, context.Background(), url, collect(&lines)); err != nil {
		t.Fatal(err)
	}
	if reg.probes != 0 || s.shadowedByData(name) || !strings.Contains(strings.Join(lines, " "), "cannot safely stage") {
		t.Fatalf("unexpected legacy staging result: %v", lines)
	}
	// An image advertising approval must never retry on the legacy path.
	s.supportsDriverGate = func(context.Context) (bool, error) { return true, nil }
	if err := reg.run(s, context.Background(), url, collect(&lines)); err == nil {
		t.Fatal("ignored missing boot helper on a gated build")
	}
}
