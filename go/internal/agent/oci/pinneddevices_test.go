package oci

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/board"
	"github.com/wendylabsinc/wendy/go/internal/agent/gpudiscovery"
)

// withStubbedStat points statDeviceNode at a fixed table for the duration of a
// test, so the cases can cover devices this machine does not have.
func withStubbedStat(t *testing.T, nodes map[string][2]int64) {
	t.Helper()
	orig := statDeviceNode
	origResolve := resolvePinnedDevice
	t.Cleanup(func() { statDeviceNode = orig; resolvePinnedDevice = origResolve })
	statDeviceNode = func(p string) (int64, int64, error) {
		n, ok := nodes[p]
		if !ok {
			return 0, 0, os.ErrNotExist
		}
		return n[0], n[1], nil
	}
	resolvePinnedDevice = func(pin PinnedDevice) (int64, int64, error) { return statDeviceNode(pin.sourcePath()) }
}

func pinnedSpec() *Spec {
	return &Spec{Linux: &Linux{Resources: &LinuxResources{}}}
}

func ruleFor(t *testing.T, spec *Spec, major, minor int64) bool {
	t.Helper()
	for _, r := range spec.Linux.Resources.Devices {
		if r.Major != nil && r.Minor != nil && *r.Major == major && *r.Minor == minor {
			return true
		}
	}
	return false
}

// The case main cannot reach at all: a device bound into the container with its
// numbers pinned only in a cgroup rule. The rule is an anonymous triple, so
// without a record there is nothing to re-resolve it from. AMD's /dev/kfd, i2c
// and serial all take this shape.
func TestRefreshHostDeviceNumbers_RepairsCgroupOnlyPin(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{"/dev/kfd": {510, 0}})

	spec := pinnedSpec()
	// How addScopedCharDevice leaves a spec: a bind mount, a pinned rule, and
	// no device entry.
	spec.Mounts = append(spec.Mounts, Mount{Destination: "/dev/kfd", Source: "/dev/kfd", Type: "bind"})
	maj, min := int64(497), int64(0)
	spec.Linux.Resources.Devices = append(spec.Linux.Resources.Devices, LinuxDeviceCgroup{
		Allow: true, Type: "c", Major: &maj, Minor: &min, Access: "rw",
	})
	RecordPinnedDevice(spec, "/dev/kfd", "c", 497, 0)

	got := RefreshHostDeviceNumbers(spec)
	if !got.Changed() {
		t.Fatalf("Changed() = false; want the moved /dev/kfd repaired (%+v)", got)
	}
	if !ruleFor(t, spec, 510, 0) {
		t.Errorf("cgroup rules = %+v; want one allowing 510:0 — otherwise the bound node is right but blocked", spec.Linux.Resources.Devices)
	}
	if ruleFor(t, spec, 497, 0) {
		t.Error("stale 497:0 rule left behind; the container keeps an allowance for whatever now owns that number")
	}
}

// A device entry and its rule must move together: repairing one without the
// other leaves the container with a node it may not open.
func TestRefreshHostDeviceNumbers_RepairsEntryAndRuleTogether(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{"/dev/nvgpu/igpu0/ctrl": {498, 4}})

	spec := pinnedSpec()
	addExactDeviceNodes(spec, []nvidiaDeviceNode{{path: "/dev/nvgpu/igpu0/ctrl", major: 497, minor: 16}})

	if got := RefreshHostDeviceNumbers(spec); !got.Changed() {
		t.Fatalf("Changed() = false; want the moved node repaired (%+v)", got)
	}
	if dev := spec.Linux.Devices[0]; dev.Major != 498 || dev.Minor != 4 {
		t.Errorf("device entry = %d:%d; want 498:4", dev.Major, dev.Minor)
	}
	if !ruleFor(t, spec, 498, 4) {
		t.Errorf("cgroup rules = %+v; want one allowing 498:4", spec.Linux.Resources.Devices)
	}
}

// Recording happens at the pinning site, so a spec built through the normal
// entitlement path is repairable without anyone re-deriving anything.
func TestAddScopedCharDevice_RecordsItsPin(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{"/dev/ttyACM0": {166, 0}})

	spec := pinnedSpec()
	if _, _, err := addScopedCharDevice(spec, "/dev/ttyACM0"); err != nil {
		t.Fatalf("addScopedCharDevice: %v", err)
	}

	pins := decodePinnedDevices(spec)
	if len(pins) != 1 || pins[0].Path != "/dev/ttyACM0" || pins[0].Major != 166 {
		t.Fatalf("pins = %+v; want /dev/ttyACM0 recorded at 166:0", pins)
	}
}

// A spec from an older agent carries no record. Its device entries still have
// paths, so it must stay repairable — and pick up a record on the way.
func TestRefreshHostDeviceNumbers_UpgradesUnrecordedSpec(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{"/dev/nvidia0": {195, 1}})

	spec := pinnedSpec()
	spec.Linux.Devices = []LinuxDevice{{Path: "/dev/nvidia0", Type: "c", Major: 195, Minor: 0}}

	if got := RefreshHostDeviceNumbers(spec); !got.Changed() {
		t.Fatalf("Changed() = false for an unrecorded spec; want it repaired from its device list (%+v)", got)
	}
	pins := decodePinnedDevices(spec)
	if len(pins) != 1 || pins[0].Minor != 1 {
		t.Errorf("pins = %+v; want the repaired pair recorded for next time", pins)
	}
}

// A device entry whose site forgot to record still gets repaired, because the
// refresh unions the record with the device list rather than trusting it.
func TestRefreshHostDeviceNumbers_UnionsRecordWithDeviceList(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{
		"/dev/kfd":               {510, 0},
		"/dev/dri/renderD128":    {226, 128},
		"/dev/unrecorded-device": {240, 7},
	})

	spec := pinnedSpec()
	RecordPinnedDevice(spec, "/dev/kfd", "c", 497, 0)
	spec.Linux.Devices = []LinuxDevice{
		{Path: "/dev/dri/renderD128", Type: "c", Major: 226, Minor: 128},
		{Path: "/dev/unrecorded-device", Type: "c", Major: 240, Minor: 3},
	}

	got := RefreshHostDeviceNumbers(spec)
	if len(got.Updated) != 2 {
		t.Fatalf("Updated = %v; want both the recorded pin and the unrecorded entry repaired", got.Updated)
	}
	if spec.Linux.Devices[1].Minor != 7 {
		t.Errorf("unrecorded entry minor = %d; want 7", spec.Linux.Devices[1].Minor)
	}
	if len(decodePinnedDevices(spec)) != 3 {
		t.Errorf("pins = %+v; want all three recorded after the union", decodePinnedDevices(spec))
	}
}

// Fixed-major wildcard rules for video, USB and input must remain broad.
// This does not establish that wildcard grants to dynamic majors stay valid.
func TestRefreshHostDeviceNumbers_LeavesWildcardRules(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{"/dev/kfd": {510, 0}})

	spec := pinnedSpec()
	wildcard := int64(81)
	spec.Linux.Resources.Devices = append(spec.Linux.Resources.Devices,
		LinuxDeviceCgroup{Allow: true, Type: "c", Major: &wildcard, Access: "rw"})
	RecordPinnedDevice(spec, "/dev/kfd", "c", 497, 0)

	RefreshHostDeviceNumbers(spec)

	if r := spec.Linux.Resources.Devices[0]; r.Minor != nil || *r.Major != 81 {
		t.Errorf("wildcard rule changed to %v:%v; want it untouched", r.Major, r.Minor)
	}
}

// A device that is genuinely gone is reported, never rewritten to a guess.
func TestRefreshHostDeviceNumbers_ReportsMissing(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{})

	spec := pinnedSpec()
	RecordPinnedDevice(spec, "/dev/kfd", "c", 497, 0)

	got := RefreshHostDeviceNumbers(spec)
	if got.Changed() {
		t.Error("Changed() = true for an absent device; want false")
	}
	if len(got.Missing) != 1 || got.Missing[0] != "/dev/kfd" {
		t.Errorf("Missing = %v; want [/dev/kfd]", got.Missing)
	}
}

// An absent screen node is dropped with its rule and pin instead of refusing
// the start; the cards and render nodes that are there stay as they are.
func TestRefreshHostDeviceNumbers_DropsAbsentScreenNodes(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{
		"/dev/dri/card1": {226, 1}, "/dev/dri/card2": {226, 2}, "/dev/dri/renderD128": {226, 128},
	})

	spec := pinnedSpec()
	add := func(path string, major, minor int64) {
		spec.Linux.Devices = append(spec.Linux.Devices, LinuxDevice{Path: path, Type: "c", Major: major, Minor: minor})
		spec.Linux.Resources.Devices = append(spec.Linux.Resources.Devices,
			LinuxDeviceCgroup{Allow: true, Type: "c", Major: new(major), Minor: new(minor), Access: "rwm"})
		RecordPinnedDevice(spec, path, "c", major, minor)
	}
	add("/dev/dri/card0", 226, 0)
	add("/dev/dri/card1", 226, 1)
	add("/dev/dri/card2", 226, 2)
	add("/dev/dri/renderD128", 226, 128)
	add("/dev/fb0", 29, 0)

	got := RefreshHostDeviceNumbers(spec)
	if len(got.Missing) != 0 || len(got.Errors) != 0 {
		t.Fatalf("an absent screen node refused the start: missing=%v errors=%v", got.Missing, got.Errors)
	}
	if !reflect.DeepEqual(got.Removed, []string{"/dev/dri/card0", "/dev/fb0"}) || !got.Changed() {
		t.Fatalf("Removed = %v, Changed = %v; want [/dev/dri/card0 /dev/fb0], true", got.Removed, got.Changed())
	}
	var paths []string
	for _, d := range spec.Linux.Devices {
		paths = append(paths, d.Path)
	}
	if want := []string{"/dev/dri/card1", "/dev/dri/card2", "/dev/dri/renderD128"}; !reflect.DeepEqual(paths, want) {
		t.Errorf("devices = %v; want %v", paths, want)
	}
	if ruleFor(t, spec, 226, 0) || ruleFor(t, spec, 29, 0) || !ruleFor(t, spec, 226, 1) || !ruleFor(t, spec, 226, 2) {
		t.Errorf("rules after the drop: %+v", spec.Linux.Resources.Devices)
	}
	if again := RefreshHostDeviceNumbers(spec); again.SpecModified() {
		t.Errorf("second refresh changed the spec again: %+v", again)
	}
}

// Only screen nodes are dropped: a render node is the accelerator itself, so
// one that is gone still refuses the start. The refresh then fails as a whole,
// and the absent card stays in the spec.
func TestRefreshHostDeviceNumbers_MissingRenderNodeKeepsAbsentCard(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{"/dev/dri/card1": {226, 1}})

	spec := pinnedSpec()
	for i, path := range []string{"/dev/dri/card0", "/dev/dri/card1", "/dev/dri/renderD128"} {
		spec.Linux.Devices = append(spec.Linux.Devices, LinuxDevice{Path: path, Type: "c", Major: 226, Minor: int64(i)})
		RecordPinnedDevice(spec, path, "c", 226, int64(i))
	}
	before, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}

	got := RefreshHostDeviceNumbers(spec)
	if !reflect.DeepEqual(got.Missing, []string{"/dev/dri/renderD128"}) || len(got.Removed) != 0 {
		t.Fatalf("Missing = %v, Removed = %v", got.Missing, got.Removed)
	}
	if after, _ := json.Marshal(spec); !bytes.Equal(before, after) {
		t.Error("a failed refresh changed the spec")
	}
}

// A static card has no host node to look for, so it is never taken as absent.
func TestRefreshHostDeviceNumbers_KeepsAStaticCard(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{})

	spec := pinnedSpec()
	spec.Linux.Devices = []LinuxDevice{{Path: "/dev/dri/card0", Type: "c", Major: 226, Minor: 0}}
	RecordPinnedDeviceMapping(spec, PinnedDevice{Path: "/dev/dri/card0", Type: "c", Major: 226, Minor: 0, Static: true})

	if got := RefreshHostDeviceNumbers(spec); len(got.Removed) != 0 || len(got.Missing) != 0 || len(spec.Linux.Devices) != 1 {
		t.Fatalf("a static card was touched: %+v", got)
	}
}

// With its last pin dropped the record goes too, or the next start would find
// the card pinned again.
func TestRefreshHostDeviceNumbers_DroppingTheLastPinClearsTheRecord(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{})

	spec := pinnedSpec()
	spec.Linux.Devices = []LinuxDevice{{Path: "/dev/dri/card0", Type: "c", Major: 226, Minor: 0}}
	RecordPinnedDevice(spec, "/dev/dri/card0", "c", 226, 0)

	if got := RefreshHostDeviceNumbers(spec); !reflect.DeepEqual(got.Removed, []string{"/dev/dri/card0"}) {
		t.Fatalf("Removed = %v", got.Removed)
	}
	if _, kept := spec.Annotations[pinnedDevicesAnnotation]; kept || len(spec.Linux.Devices) != 0 {
		t.Errorf("leftovers: annotations=%v devices=%v", spec.Annotations, spec.Linux.Devices)
	}
	if again := RefreshHostDeviceNumbers(spec); again.SpecModified() || len(again.Missing) != 0 {
		t.Errorf("second refresh: %+v", again)
	}
}

// Only a card that is absent is dropped. One the host has but cannot hand out
// as a device is an error, as for any other node.
func TestRefreshHostDeviceNumbers_UnreadableCardIsAnError(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{})
	resolvePinnedDevice = func(PinnedDevice) (int64, int64, error) { return 0, 0, errors.New("not a character device") }

	spec := pinnedSpec()
	spec.Linux.Devices = []LinuxDevice{{Path: "/dev/dri/card0", Type: "c", Major: 226, Minor: 0}}
	RecordPinnedDevice(spec, "/dev/dri/card0", "c", 226, 0)

	if got := RefreshHostDeviceNumbers(spec); len(got.Errors) != 1 || len(got.Removed) != 0 || len(spec.Linux.Devices) != 1 {
		t.Fatalf("an unreadable card was not reported as an error: %+v", got)
	}
}

// Two entries can share one pair. The rule stays while one of them is there.
func TestRefreshHostDeviceNumbers_DroppedCardKeepsASharedRule(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{"/dev/dri/by-path/display-card": {226, 0}})

	spec := pinnedSpec()
	spec.Linux.Devices = []LinuxDevice{
		{Path: "/dev/dri/card0", Type: "c", Major: 226, Minor: 0},
		{Path: "/dev/dri/by-path/display-card", Type: "c", Major: 226, Minor: 0},
	}
	spec.Linux.Resources.Devices = []LinuxDeviceCgroup{{Allow: true, Type: "c", Major: new(int64(226)), Minor: new(int64(0)), Access: "rwm"}}

	got := RefreshHostDeviceNumbers(spec)
	if !reflect.DeepEqual(got.Removed, []string{"/dev/dri/card0"}) || len(got.Missing) != 0 {
		t.Fatalf("Removed = %v, Missing = %v", got.Removed, got.Missing)
	}
	if !ruleFor(t, spec, 226, 0) {
		t.Error("the rule of a device that stays was dropped")
	}
}

// An up-to-date spec must not be rewritten: the caller persists only on change,
// and a spurious diff means a containerd write on every start.
func TestRefreshHostDeviceNumbers_NoopWhenCurrent(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{"/dev/kfd": {497, 0}})

	spec := pinnedSpec()
	RecordPinnedDevice(spec, "/dev/kfd", "c", 497, 0)
	before := spec.Annotations[pinnedDevicesAnnotation]

	if got := RefreshHostDeviceNumbers(spec); got.Changed() {
		t.Errorf("Changed() = true for an up-to-date spec; want false (%+v)", got)
	}
	if spec.Annotations[pinnedDevicesAnnotation] != before {
		t.Error("record rewritten with no change; the spec must serialize identically")
	}
}

// Unreadable repair metadata must not break a start — it can only cost a repair.
func TestRefreshHostDeviceNumbers_ToleratesMalformedRecord(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{"/dev/nvidia0": {195, 0}})

	spec := pinnedSpec()
	spec.Annotations = map[string]string{pinnedDevicesAnnotation: "{not json"}
	spec.Linux.Devices = []LinuxDevice{{Path: "/dev/nvidia0", Type: "c", Major: 195, Minor: 0}}

	if got := RefreshHostDeviceNumbers(spec); got.Changed() {
		t.Errorf("Changed() = true; want the malformed record ignored and the current spec left alone (%+v)", got)
	}
}

func TestRefreshHostDeviceNumbers_ToleratesEmptySpec(t *testing.T) {
	if got := RefreshHostDeviceNumbers(nil); got.Changed() {
		t.Error("RefreshHostDeviceNumbers(nil) reported a change")
	}
	if got := RefreshHostDeviceNumbers(&Spec{}); got.Changed() {
		t.Error("RefreshHostDeviceNumbers(spec without Linux) reported a change")
	}
}

// The record travels inside the spec, which is what containerd persists, so it
// must survive the JSON round-trip the agent does on every start.
func TestPinnedDevices_SurviveSpecRoundTrip(t *testing.T) {
	spec := pinnedSpec()
	RecordPinnedDevice(spec, "/dev/kfd", "c", 497, 0)

	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back Spec
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	pins := decodePinnedDevices(&back)
	if len(pins) != 1 || pins[0].Path != "/dev/kfd" {
		t.Errorf("pins after round-trip = %+v; want /dev/kfd", pins)
	}
}

// The upgrade path has to persist. A container created before pins were
// recorded gains its record on the next start even though no number moved —
// caught on real hardware, where a Jetson's GPU container kept an empty
// annotation across restarts because the caller only persisted on a change.
func TestRefreshHostDeviceNumbers_RecordCompletedSignalsAPersist(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{"/dev/nvhost-gpu": {497, 1}})

	spec := pinnedSpec()
	spec.Linux.Devices = []LinuxDevice{{Path: "/dev/nvhost-gpu", Type: "c", Major: 497, Minor: 1}}

	got := RefreshHostDeviceNumbers(spec)
	if got.Changed() {
		t.Errorf("Changed() = true; nothing moved (%+v)", got)
	}
	if !got.RecordCompleted {
		t.Error("RecordCompleted = false; the record was written and must be persisted")
	}
	if !got.SpecModified() {
		t.Error("SpecModified() = false; the caller would skip the write and the record would never land")
	}
	if len(decodePinnedDevices(spec)) != 1 {
		t.Errorf("pins = %+v; want the device recorded", decodePinnedDevices(spec))
	}
}

// Once recorded, a start must not rewrite the spec again — otherwise every
// start of every GPU app becomes a containerd write.
func TestRefreshHostDeviceNumbers_RecordCompletedOnlyOnce(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{"/dev/nvhost-gpu": {497, 1}})

	spec := pinnedSpec()
	spec.Linux.Devices = []LinuxDevice{{Path: "/dev/nvhost-gpu", Type: "c", Major: 497, Minor: 1}}

	if first := RefreshHostDeviceNumbers(spec); !first.RecordCompleted {
		t.Fatal("first refresh did not record")
	}
	if second := RefreshHostDeviceNumbers(spec); second.SpecModified() {
		t.Errorf("second refresh reported SpecModified = true (%+v); want no further writes", second)
	}
}

func TestRefreshHostDeviceNumbers_AnnotationCannotHideStaleEntry(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{"/dev/nvidia-uvm": {498, 0}})
	spec := pinnedSpec()
	// CDI's explicit pair is stale; the entitlement discovers the current pair.
	addExactDeviceNodes(spec, []nvidiaDeviceNode{{path: "/dev/nvidia-uvm", major: 497, minor: 0}})
	addExactDeviceNodes(spec, []nvidiaDeviceNode{{path: "/dev/nvidia-uvm", major: 498, minor: 0}})
	DedupeDevices(spec)
	result := RefreshHostDeviceNumbers(spec)
	if !result.Changed() || spec.Linux.Devices[0].Major != 498 {
		t.Fatalf("stale finalized entry survived refresh: %+v; result=%+v", spec.Linux.Devices[0], result)
	}
	if again := RefreshHostDeviceNumbers(spec); again.SpecModified() {
		t.Fatalf("second refresh should be unchanged: %+v", again)
	}
}

func TestRefreshHostDeviceNumbers_PiLegacyFallback(t *testing.T) {
	source := installFakeVCIO(t, 249)
	withNVIDIAGPUDiscovered(t, false)
	withoutQualcommGPU(t)
	origGlobs, origKfd := nvidiaDeviceGlobs, kfdDevicePath
	t.Cleanup(func() { nvidiaDeviceGlobs = origGlobs; kfdDevicePath = origKfd })
	nvidiaDeviceGlobs = []string{filepath.Join(t.TempDir(), "no-nvidia-*")}
	kfdDevicePath = filepath.Join(t.TempDir(), "no-kfd")
	withStubbedStat(t, map[string][2]int64{})
	spec := DefaultSpec("/rootfs", []string{"/bin/sh"})
	applyGPU(spec)
	if len(spec.Linux.Devices) != 0 {
		t.Fatalf("Pi injected NVIDIA entries: %+v", spec.Linux.Devices)
	}
	if m, ok := mountForDest(spec, "/dev/vcio"); !ok || m.Source != source {
		t.Fatal("missing VideoCore mount")
	}
	addLegacyNVIDIAFallback(spec)
	result := RefreshHostDeviceNumbers(spec)
	if len(result.Missing) != 0 || len(result.Removed) != 5 || !result.SpecModified() {
		t.Fatalf("migration: %+v", result)
	}
	if hasMajorRule(spec, 195) || !hasMajorRule(spec, 249) {
		t.Fatal("migration changed the wrong grants")
	}
	if again := RefreshHostDeviceNumbers(spec); again.SpecModified() {
		t.Fatalf("migration not idempotent: %+v", again)
	}
}

// addLegacyNVIDIAFallback reconstructs the five synthetic major-195 entries an
// older agent's gpu entitlement left in an existing container.
func addLegacyNVIDIAFallback(spec *Spec) {
	for _, path := range []string{"/dev/nvidia0", "/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools", "/dev/nvidia-modeset"} {
		spec.Linux.Devices = append(spec.Linux.Devices, LinuxDevice{Path: path, Type: "c", Major: 195})
		RecordPinnedDevice(spec, path, "c", 195, 0)
	}
	maj := int64(195)
	spec.Linux.Resources.Devices = append(spec.Linux.Resources.Devices, LinuxDeviceCgroup{Allow: true, Type: "c", Major: &maj, Access: "rw"})
}

func TestRefreshHostDeviceNumbers_MaliLegacyFallback(t *testing.T) {
	dev := installFakeRenderNodeGPU(t, map[string][2]int64{"renderD128": {226, 128}}, rockchipMaliGPUs...)
	origGlobs, origBoard := nvidiaDeviceGlobs, boardDetect
	t.Cleanup(func() { nvidiaDeviceGlobs, boardDetect = origGlobs, origBoard })
	nvidiaDeviceGlobs = []string{filepath.Join(t.TempDir(), "no-nvidia-*")}
	boardDetect = func() board.Info { return board.Info{Kind: board.Generic} }
	render := filepath.Join(dev, "dri", "renderD128")
	withStubbedStat(t, map[string][2]int64{render: {226, 128}})

	spec := DefaultSpec("/rootfs", []string{"/bin/sh"})
	applyGPU(spec)
	addLegacyNVIDIAFallback(spec)
	result := RefreshHostDeviceNumbers(spec)
	if len(result.Missing) != 0 || len(result.Removed) != 5 || !result.SpecModified() {
		t.Fatalf("migration: %+v", result)
	}
	if hasMajorRule(spec, 195) || !hasExactDeviceRule(spec, 226, 128) {
		t.Fatal("migration changed the wrong grants")
	}
	if _, ok := deviceForPath(spec, render); !ok {
		t.Fatal("migration dropped the render node")
	}
	if again := RefreshHostDeviceNumbers(spec); again.SpecModified() {
		t.Fatalf("migration not idempotent: %+v", again)
	}
}

// The legacy entries go only where today's gpu entitlement grants something
// else, so a fresh deploy and a refreshed container agree.
func TestRemoveLegacyNVIDIAFallbackFollowsTheGPUGrant(t *testing.T) {
	for name, tc := range map[string]struct {
		gpus            []gpudiscovery.Device
		kfd, liveNVIDIA bool
		wantRemoved     int
	}{
		"mali":                  {gpus: rockchipMaliGPUs, wantRemoved: 5},
		"amd":                   {kfd: true, wantRemoved: 5},
		"no gpu":                {wantRemoved: 0},
		"mali with nvidia node": {gpus: rockchipMaliGPUs, liveNVIDIA: true, wantRemoved: 0},
		// An AMD APU beside an NVIDIA dGPU whose module has not loaded yet.
		"amd with nvidia gpu":   {gpus: []gpudiscovery.Device{{Path: "/dev/dri/card1", Vendor: "nvidia"}}, kfd: true, wantRemoved: 0},
		"jetson, no live nodes": {gpus: []gpudiscovery.Device{{Path: "/dev/nvidia0", Vendor: "nvidia"}}, wantRemoved: 0},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			origGlobs, origStat, origBoard, origKFD := nvidiaDeviceGlobs, statCharDevice, boardDetect, kfdDevicePath
			t.Cleanup(func() {
				nvidiaDeviceGlobs, statCharDevice, boardDetect, kfdDevicePath = origGlobs, origStat, origBoard, origKFD
			})
			withHostGPUs(t, tc.gpus...)
			boardDetect = func() board.Info { return board.Info{Kind: board.Generic} }
			kfdDevicePath = filepath.Join(dir, "kfd")
			if tc.kfd {
				if err := os.WriteFile(kfdDevicePath, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			nvidia := filepath.Join(dir, "nvidia0")
			nvidiaDeviceGlobs = []string{filepath.Join(dir, "nvidia*")}
			if tc.liveNVIDIA {
				if err := os.WriteFile(nvidia, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			statCharDevice = func(p string) (int64, int64, error) {
				if p == nvidia && tc.liveNVIDIA {
					return 195, 0, nil
				}
				return 0, 0, os.ErrNotExist
			}

			spec := pinnedSpec()
			addLegacyNVIDIAFallback(spec)
			if removed := removeLegacyNVIDIAFallback(spec); len(removed) != tc.wantRemoved {
				t.Fatalf("removed %v, want %d entries", removed, tc.wantRemoved)
			}
			if got := hasMajorRule(spec, 195); got != (tc.wantRemoved == 0) {
				t.Errorf("major-195 rule kept = %v, want %v", got, tc.wantRemoved == 0)
			}
		})
	}
}

func TestRefreshHostDeviceNumbers_ReconcilesCompletePolicy(t *testing.T) {
	cases := []struct {
		name          string
		before, after map[string][2]int64
	}{
		{"duplicates", map[string][2]int64{"/dev/a": {497, 0}}, map[string][2]int64{"/dev/a": {498, 0}}},
		{"split alias", map[string][2]int64{"/dev/a": {497, 0}, "/dev/b": {497, 0}}, map[string][2]int64{"/dev/a": {498, 0}, "/dev/b": {497, 0}}},
		{"swap", map[string][2]int64{"/dev/a": {497, 0}, "/dev/b": {498, 0}}, map[string][2]int64{"/dev/a": {498, 0}, "/dev/b": {497, 0}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withStubbedStat(t, tc.after)
			spec := pinnedSpec()
			// Repeated independent provisioners also produce split read/write rules.
			for path, pair := range tc.before {
				spec.Linux.Devices = append(spec.Linux.Devices, LinuxDevice{Path: path, Type: "c", Major: pair[0], Minor: pair[1]})
				RecordPinnedDevice(spec, path, "c", pair[0], pair[1])
				for _, access := range []string{"r", "w", "r"} {
					spec.Linux.Resources.Devices = append(spec.Linux.Resources.Devices, LinuxDeviceCgroup{Allow: true, Type: "c", Major: new(pair[0]), Minor: new(pair[1]), Access: access})
				}
			}
			RefreshHostDeviceNumbers(spec)
			wanted := map[[2]int64]bool{}
			for _, pair := range tc.after {
				wanted[pair] = true
				if !ruleFor(t, spec, pair[0], pair[1]) {
					t.Fatalf("lost allowance for %v", pair)
				}
			}
			for _, rule := range spec.Linux.Resources.Devices {
				if !wanted[[2]int64{*rule.Major, *rule.Minor}] {
					t.Fatalf("stale rule: %+v", rule)
				}
				if rule.Access != "r" && rule.Access != "w" {
					t.Fatalf("invented permission: %+v", rule)
				}
			}
			if again := RefreshHostDeviceNumbers(spec); again.SpecModified() {
				t.Fatalf("not idempotent: %+v", again)
			}
		})
	}
}

func TestRefreshHostDeviceNumbers_DoesNotInventAccess(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{"/dev/a": {498, 0}})
	spec := pinnedSpec()
	spec.Linux.Devices = []LinuxDevice{{Path: "/dev/a", Type: "c", Major: 497}}
	spec.Linux.Resources.Devices = []LinuxDeviceCgroup{{Allow: false, Access: "rwm"}, {Allow: false, Type: "c", Major: new(int64(497)), Minor: new(int64(0)), Access: "w"}}
	RefreshHostDeviceNumbers(spec)
	for _, rule := range spec.Linux.Resources.Devices {
		if rule.Allow {
			t.Fatal("created an allowance")
		}
	}
	if len(spec.Linux.Resources.Devices) != 2 || *spec.Linux.Resources.Devices[1].Major != 498 {
		t.Fatal("deny policy not preserved")
	}
}

func TestRefreshHostDeviceNumbers_RejectsRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	spec := pinnedSpec()
	addExactDeviceNodes(spec, []nvidiaDeviceNode{{path: path, major: 497}})
	result := RefreshHostDeviceNumbers(spec)
	if len(result.Errors) != 1 || len(result.Missing) != 0 || spec.Linux.Devices[0].Major != 497 {
		t.Fatalf("invalid node not distinguished: %+v", result)
	}
}

func TestResolveDeviceNode_SymlinkAndTypePolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device")
	if err := os.Symlink(os.DevNull, path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ResolveDeviceNode(path, "c", true); err != nil {
		t.Fatalf("CDI symlink rejected: %v", err)
	}
	if _, _, err := ResolveDeviceNode(path, "c", false); err == nil {
		t.Fatal("entitlement symlink accepted")
	}
	if _, _, err := ResolveDeviceNode(path, "b", true); err == nil {
		t.Fatal("character node accepted as block device")
	}
}

func TestRefreshHostDeviceNumbers_PartialRefreshMustNotMergePermissions(t *testing.T) {
	nodes := map[string][2]int64{"/dev/a": {498, 0}}
	withStubbedStat(t, nodes)
	s := pinnedSpec()
	for i, path := range []string{"/dev/a", "/dev/b"} {
		maj := int64(497 + i)
		s.Linux.Devices = append(s.Linux.Devices, LinuxDevice{Path: path, Type: "c", Major: maj})
		RecordPinnedDevice(s, path, "c", maj, 0)
		access := "r"
		if i == 1 {
			access = "rw"
		}
		s.Linux.Resources.Devices = append(s.Linux.Resources.Devices, LinuxDeviceCgroup{Allow: true, Type: "c", Major: new(maj), Minor: new(int64(0)), Access: access})
	}
	before, _ := json.Marshal(s)
	first := RefreshHostDeviceNumbers(s)
	after, _ := json.Marshal(s)
	if first.SpecModified() || !bytes.Equal(before, after) {
		t.Fatal("failed refresh changed the spec")
	}
	if len(first.Missing) != 1 {
		t.Fatalf("expected missing b: %+v", first)
	}
	// Once b returns, resolve the original coherent generation.
	nodes["/dev/b"] = [2]int64{499, 0}
	recovered := RefreshHostDeviceNumbers(s)
	if len(recovered.Errors) != 0 || len(recovered.Missing) != 0 || !recovered.Changed() {
		t.Fatalf("recovery failed: %+v", recovered)
	}
	for _, r := range s.Linux.Resources.Devices {
		if r.Allow && *r.Major == 498 && r.Access == "rw" {
			t.Fatal("read-only a gained write access from temporarily missing b")
		}
	}
}

func TestRefreshHostDeviceNumbers_MixedGenerationPinsMustNotMergePermissions(t *testing.T) {
	withStubbedStat(t, map[string][2]int64{"/dev/a": {498, 0}, "/dev/b": {499, 0}})
	s := pinnedSpec()
	for i, path := range []string{"/dev/a", "/dev/b"} {
		old := int64(497 + i)
		s.Linux.Devices = append(s.Linux.Devices, LinuxDevice{Path: path, Type: "c", Major: old})
		// CDI kept its old device entry; entitlement recorded a current pair.
		RecordPinnedDevice(s, path, "c", old+1, 0)
		access := "r"
		if i == 1 {
			access = "rw"
		}
		s.Linux.Resources.Devices = append(s.Linux.Resources.Devices, LinuxDeviceCgroup{Allow: true, Type: "c", Major: new(old), Minor: new(int64(0)), Access: access})
		s.Linux.Resources.Devices = append(s.Linux.Resources.Devices, LinuxDeviceCgroup{Allow: true, Type: "c", Major: new(old + 1), Minor: new(int64(0)), Access: access})
	}
	before, _ := json.Marshal(s)
	result := RefreshHostDeviceNumbers(s)
	after, _ := json.Marshal(s)
	if len(result.Errors) != 1 || !strings.Contains(result.Errors[0].Error(), "ambiguous device rule ownership") {
		t.Fatalf("expected actionable ambiguity error: %+v", result)
	}
	if result.SpecModified() || !bytes.Equal(before, after) {
		t.Fatal("ambiguous refresh changed the spec")
	}
}

func TestRemovePinnedDevice(t *testing.T) {
	spec := pinnedSpec()
	RecordPinnedDevice(spec, "/dev/a", "c", 10, 1)
	RecordPinnedDevice(spec, "/dev/b", "c", 10, 2)

	RemovePinnedDevice(spec, "/dev/a")
	if _, ok := LookupPinnedDevice(spec, "/dev/a"); ok {
		t.Error("/dev/a still pinned")
	}
	if pin, ok := LookupPinnedDevice(spec, "/dev/b"); !ok || pin.Major != 10 || pin.Minor != 2 {
		t.Errorf("/dev/b = %+v, %v; want kept at 10:2", pin, ok)
	}

	RemovePinnedDevice(spec, "/dev/b")
	if _, ok := spec.Annotations[pinnedDevicesAnnotation]; ok {
		t.Errorf("annotation = %q; want it gone with the last pin", spec.Annotations[pinnedDevicesAnnotation])
	}
}
