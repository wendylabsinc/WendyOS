package cdi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/oci"
)

const nullNode = `{"path":"/dev/null"}`

func addonJSON(kind, devices, extra string) string {
	return `{"cdiVersion":"0.6.0","kind":"` + kind + `","devices":[` + devices + `]` + extra + `}`
}

func addonDevice(name, edits string) string {
	return `{"name":"` + name + `","containerEdits":{` + edits + `}}`
}

func deviceNodes(nodes ...string) string {
	return `"deviceNodes":[` + strings.Join(nodes, ",") + `]`
}

// useAddonSpecs points the agent at a spec directory holding specs, by kind.
func useAddonSpecs(t *testing.T, specs map[string]string) {
	t.Helper()
	old := AddonSpecDir
	AddonSpecDir = t.TempDir()
	t.Cleanup(func() { AddonSpecDir = old })
	for kind, content := range specs {
		path := filepath.Join(AddonSpecDir, kind+".json")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func hostNumbers(t *testing.T, path string) (int64, int64) {
	t.Helper()
	major, minor, err := oci.ResolveDeviceNode(path, "c", true)
	if err != nil {
		t.Skipf("no %s on this host: %v", path, err)
	}
	return major, minor
}

func specJSON(t *testing.T, spec *oci.Spec) string {
	t.Helper()
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func allowRules(spec *oci.Spec) []oci.LinuxDeviceCgroup {
	return slices.DeleteFunc(slices.Clone(spec.Linux.Resources.Devices), func(r oci.LinuxDeviceCgroup) bool { return !r.Allow })
}

func mustGrant(t *testing.T, spec *oci.Spec, names ...string) {
	t.Helper()
	for _, name := range names {
		if err := GrantAddonDevices(spec, name); err != nil {
			t.Fatalf("GrantAddonDevices %s: %v", name, err)
		}
	}
}

func TestAddonSpecsSupported(t *testing.T) {
	useAddonSpecs(t, nil)
	if !AddonSpecsSupported() {
		t.Error("existing directory reported unsupported")
	}
	AddonSpecDir = filepath.Join(AddonSpecDir, "missing")
	if AddonSpecsSupported() {
		t.Error("missing directory reported supported")
	}
}

func TestParseAddonSpecValid(t *testing.T) {
	for name, content := range map[string]string{
		"minimal": addonJSON("wendy.sh/test", addonDevice("hello", deviceNodes(nullNode)), ""),
		"every allowed field": addonJSON("wendy.sh/test",
			addonDevice("hello", deviceNodes(`{"path":"/dev/hello","type":"c","permissions":"rw"}`)+`,"env":["HELLO_1="]`),
			`,"containerEdits":{"env":["HELLO=a=b"],"deviceNodes":[{"path":"/dev/ctl","type":"b"}]}`),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseAddonSpec([]byte(content), "wendy.sh/test"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestParseAddonSpecRejects(t *testing.T) {
	hello := addonDevice("hello", deviceNodes(nullNode))
	devices := func(list string) string { return addonJSON("wendy.sh/test", list, "") }
	edits := func(e string) string { return devices(addonDevice("hello", deviceNodes(nullNode)+","+e)) }
	node := func(fields string) string {
		return devices(addonDevice("hello", deviceNodes(`{"path":"/dev/hello",`+fields+`}`)))
	}
	top := func(extra string) string { return addonJSON("wendy.sh/test", hello, extra) }

	for name, content := range map[string]string{
		"another kind":           addonJSON("wendy.sh/other", hello, ""),
		"empty hooks":            edits(`"hooks":[]`),
		"null hostPath":          node(`"hostPath":null`),
		"hooks":                  edits(`"hooks":[{"hookName":"createRuntime","path":"/bin/x"}]`),
		"spec-level mounts":      top(`,"containerEdits":{"mounts":[{"hostPath":"/a","containerPath":"/b"}]}`),
		"unknown edit":           edits(`"intelRdt":{}`),
		"unknown top-level key":  top(`,"annotations":{}`),
		"unknown device key":     devices(`{"name":"hello","annotations":{}}`),
		"unknown node key":       node(`"uid":0`),
		"hostPath":               node(`"hostPath":"/dev/null"`),
		"major":                  node(`"major":1`),
		"minor":                  node(`"minor":0`),
		"fileMode":               node(`"fileMode":438`),
		"type p":                 node(`"type":"p"`),
		"permissions empty":      node(`"permissions":""`),
		"permissions null":       node(`"permissions":null`),
		"spec permissions":       top(`,"containerEdits":{"deviceNodes":[{"path":"/dev/null","permissions":null}]}`),
		"type empty":             node(`"type":""`),
		"type null":              node(`"type":null`),
		"permissions not string": node(`"permissions":6`),
		"permissions bad letter": node(`"permissions":"rx"`),
		"path outside /dev":      devices(addonDevice("hello", deviceNodes(`{"path":"/sys/x"}`))),
		"path traversal":         devices(addonDevice("hello", deviceNodes(`{"path":"/dev/../etc/x"}`))),
		"path missing":           devices(addonDevice("hello", deviceNodes(`{"type":"c"}`))),
		"spec-level node":        top(`,"containerEdits":{"deviceNodes":[{"path":"/sys/x"}]}`),
		"env LD_PRELOAD":         edits(`"env":["LD_PRELOAD=/x.so"]`),
		"spec-level WENDY_":      top(`,"containerEdits":{"env":["WENDY_APP_ID=other"]}`),
		"device without nodes":   devices(hello + "," + addonDevice("config", `"env":["A=1"]`)),
		"device name all":        devices(addonDevice("all", deviceNodes(nullNode))),
		"device name newline":    devices(addonDevice(`hello\n`, deviceNodes(nullNode))),
		"device name missing":    devices(addonDevice("", deviceNodes(nullNode))),
		"duplicate device names": devices(hello + "," + hello),
		"no devices":             devices(""),
		"not an object":          `[]`,
		"trailing data":          top("") + `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseAddonSpec([]byte(content), "wendy.sh/test"); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestAddonEditsSelectsDevices(t *testing.T) {
	hostNumbers(t, "/dev/null")
	hostNumbers(t, "/dev/zero")
	useAddonSpecs(t, map[string]string{
		"wendy.sh/test": addonJSON("wendy.sh/test", strings.Join([]string{
			addonDevice("null", deviceNodes(nullNode)),
			addonDevice("zero", deviceNodes(`{"path":"/dev/zero"}`)),
			addonDevice("half", deviceNodes(nullNode, `{"path":"/dev/wendyos_absent"}`)),
			addonDevice("block", deviceNodes(`{"path":"/dev/null","type":"b"}`)),
			addonDevice("dir", deviceNodes(`{"path":"/dev/fd"}`)),
		}, ","), `,"containerEdits":{"env":["HELLO=1"]}`),
		"wendy.sh/gone": addonJSON("wendy.sh/gone", addonDevice("a", deviceNodes(`{"path":"/dev/wendyos_absent"}`)), ""),
	})
	for name, want := range map[string][]string{
		"wendy.sh/test=zero":  {"/dev/zero"},
		"wendy.sh/test=all":   {"/dev/null", "/dev/zero"},
		"wendy.sh/test=other": nil,
		"wendy.sh/gone=all":   nil,
		"wendy.sh/none=all":   nil,
		"../wendy.sh/test=a":  nil,
	} {
		edits, err := addonEdits(name)
		if want == nil {
			if err == nil {
				t.Errorf("%s: got %+v, want an error", name, edits)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var got []string
		for _, n := range edits.DeviceNodes {
			got = append(got, n.Path)
		}
		if !slices.Equal(got, want) || !slices.Equal(edits.Env, []string{"HELLO=1"}) {
			t.Errorf("%s: nodes %v, env %v; want nodes %v and the spec-level env", name, got, edits.Env, want)
		}
	}
}

func TestGrantAddonDevices(t *testing.T) {
	major, minor := hostNumbers(t, "/dev/null")
	zeroMajor, zeroMinor := hostNumbers(t, "/dev/zero")
	useAddonSpecs(t, map[string]string{"wendy.sh/test": addonJSON("wendy.sh/test",
		addonDevice("hello", deviceNodes(nullNode, `{"path":"/dev/zero","permissions":"r"}`)), "")})
	spec := oci.DefaultSpec("rootfs", nil)
	mustGrant(t, spec, "wendy.sh/test=hello")

	want := []oci.LinuxDevice{
		{Path: "/dev/null", Type: "c", Major: major, Minor: minor},
		{Path: "/dev/zero", Type: "c", Major: zeroMajor, Minor: zeroMinor},
	}
	if !slices.Equal(spec.Linux.Devices, want) {
		t.Errorf("devices = %+v; want %+v", spec.Linux.Devices, want)
	}
	rules := allowRules(spec)
	if len(rules) != 2 || rules[0].Access != "rwm" || rules[1].Access != "r" {
		t.Fatalf("allow rules = %+v; want rwm, then r", rules)
	}
	for i, r := range rules {
		if r.Type != "c" || r.Major == nil || *r.Major != want[i].Major || r.Minor == nil || *r.Minor != want[i].Minor {
			t.Errorf("rule %d = %+v; want exactly %s", i, r, want[i].Path)
		}
	}
	if !strings.Contains(spec.Annotations["sh.wendy/pinned-devices"], `"/dev/null"`) {
		t.Errorf("pins = %s; want /dev/null recorded", spec.Annotations["sh.wendy/pinned-devices"])
	}
}

// An add-on cannot replace a variable the image or the app already has.
func TestGrantAddonDevicesEnvIsADefault(t *testing.T) {
	hostNumbers(t, "/dev/null")
	useAddonSpecs(t, map[string]string{"wendy.sh/test": addonJSON("wendy.sh/test",
		addonDevice("hello", deviceNodes(nullNode)+`,"env":["PATH=/opt","HELLO=device","OTHER=1"]`), `,"containerEdits":{"env":["HELLO=spec"]}`)})
	spec := oci.DefaultSpec("rootfs", nil)
	want := append(slices.Clone(spec.Process.Env), "HELLO=spec", "OTHER=1")
	mustGrant(t, spec, "wendy.sh/test=hello")
	if !slices.Equal(spec.Process.Env, want) {
		t.Errorf("env = %v; want %v", spec.Process.Env, want)
	}
}

func TestRemoveAddonDevicesUndoesEveryGrant(t *testing.T) {
	hostNumbers(t, "/dev/null")
	hostNumbers(t, "/dev/zero")
	useAddonSpecs(t, map[string]string{
		"wendy.sh/test": addonJSON("wendy.sh/test",
			addonDevice("hello", deviceNodes(nullNode)+`,"env":["HELLO=1","IMAGE=1"]`)+","+addonDevice("zero", deviceNodes(`{"path":"/dev/zero"}`)),
			`,"containerEdits":{"deviceNodes":[{"path":"/dev/zero","permissions":"rw"}]}`),
		"wendy.sh/other": addonJSON("wendy.sh/other", addonDevice("a", deviceNodes(nullNode)), ""),
	})
	spec := oci.DefaultSpec("rootfs", nil)
	spec.Process.Env = append(spec.Process.Env, "IMAGE=1")
	oci.RecordPinnedDevice(spec, "/dev/other", "c", 10, 200)
	nvidia := &CDISpecification{Kind: "nvidia.com/gpu", Devices: []CDIDevice{{Name: "all", ContainerEdits: CDIContainerEdits{
		DeviceNodes: []CDIDeviceNode{{Path: "/dev/nvidia-test", HostPath: "/dev/zero"}},
		Env:         []string{"NVIDIA_VISIBLE_DEVICES=void"},
	}}}}
	if err := ApplyCDIDevice(spec, nvidia, "all"); err != nil {
		t.Fatal(err)
	}
	before := specJSON(t, spec)

	mustGrant(t, spec, "wendy.sh/other=a", "wendy.sh/test=all", "wendy.sh/test=hello")
	if err := RemoveAddonDevices(spec); err != nil {
		t.Fatal(err)
	}
	if got := specJSON(t, spec); got != before {
		t.Errorf("after remove:\n%s\nwant:\n%s", got, before)
	}
}

// An older agent repairs a device number without updating the add-on's record.
func TestRemoveAddonDevicesFollowsARepairedNumber(t *testing.T) {
	hostNumbers(t, "/dev/null")
	useAddonSpecs(t, map[string]string{"wendy.sh/test": addonJSON("wendy.sh/test", addonDevice("hello", deviceNodes(nullNode)), "")})
	spec := oci.DefaultSpec("rootfs", nil)
	before := specJSON(t, spec)
	mustGrant(t, spec, "wendy.sh/test=hello")
	spec.Linux.Devices[0].Minor = 200
	rules := spec.Linux.Resources.Devices
	rules[len(rules)-1].Minor = new(int64(200))
	oci.RecordPinnedDevice(spec, "/dev/null", "c", spec.Linux.Devices[0].Major, 200)

	if err := RemoveAddonDevices(spec); err != nil {
		t.Fatal(err)
	}
	if got := specJSON(t, spec); got != before {
		t.Errorf("after remove:\n%s\nwant:\n%s", got, before)
	}
}

// A device another provisioner granted first is shared, and stays after the
// add-on's grant is taken back.
func TestAddonDevicesShareAnEarlierGrant(t *testing.T) {
	major, minor := hostNumbers(t, "/dev/null")
	useAddonSpecs(t, map[string]string{"wendy.sh/test": addonJSON("wendy.sh/test", addonDevice("hello", deviceNodes(nullNode)), "")})
	entry := func(spec *oci.Spec) {
		spec.Linux.Devices = append(spec.Linux.Devices, oci.LinuxDevice{Path: "/dev/null", Type: "c", Major: major, Minor: minor})
	}
	pin := func(spec *oci.Spec) { oci.RecordPinnedDevice(spec, "/dev/null", "c", major, minor) }
	for name, grant := range map[string]func(*oci.Spec){
		"device entry and pin": func(spec *oci.Spec) { entry(spec); pin(spec) },
		"unrecorded entry":     entry,
		"bind mount's pin":     pin,
	} {
		t.Run(name, func(t *testing.T) {
			spec := oci.DefaultSpec("rootfs", nil)
			grant(spec)
			spec.Linux.Resources.Devices = append(spec.Linux.Resources.Devices,
				oci.LinuxDeviceCgroup{Allow: true, Type: "c", Major: new(major), Minor: new(minor), Access: "rw"})
			before, entries := specJSON(t, spec), len(spec.Linux.Devices)

			mustGrant(t, spec, "wendy.sh/test=hello")
			if len(spec.Linux.Devices) != entries {
				t.Errorf("devices = %+v; want none added", spec.Linux.Devices)
			}
			if rules := allowRules(spec); len(rules) != 2 || rules[1].Access != "rwm" {
				t.Errorf("allow rules = %+v; want the earlier rw and the add-on's rwm", rules)
			}
			if err := RemoveAddonDevices(spec); err != nil {
				t.Fatal(err)
			}
			if got := specJSON(t, spec); got != before {
				t.Errorf("after remove:\n%s\nwant:\n%s", got, before)
			}
		})
	}
}

// One container path is one device: two add-ons share it, and a path that names
// another device already is refused instead of silently giving that one.
func TestAddonDevicesOnOnePath(t *testing.T) {
	major, minor := hostNumbers(t, "/dev/null")
	useAddonSpecs(t, map[string]string{
		"a.example/npu": addonJSON("a.example/npu", addonDevice("n0", deviceNodes(`{"path":"/dev/null","permissions":"r"}`)), ""),
		"b.example/npu": addonJSON("b.example/npu", addonDevice("n0", deviceNodes(`{"path":"/dev/null","permissions":"w"}`)), ""),
	})
	spec := oci.DefaultSpec("rootfs", nil)
	mustGrant(t, spec, "a.example/npu=n0", "b.example/npu=n0")
	if rules := allowRules(spec); len(spec.Linux.Devices) != 1 || len(rules) != 2 {
		t.Errorf("devices %+v, allow rules %+v; want one device and both rules", spec.Linux.Devices, rules)
	}

	other := oci.DefaultSpec("rootfs", nil)
	oci.RecordPinnedDeviceMapping(other, oci.PinnedDevice{Path: "/dev/null", HostPath: "/dev/zero", Type: "c", Major: major, Minor: minor + 1})
	if err := GrantAddonDevices(other, "a.example/npu=n0"); err == nil {
		t.Error("granted a path that names another device")
	}
}
