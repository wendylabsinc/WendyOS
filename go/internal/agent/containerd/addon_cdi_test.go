package containerd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/plugins/content/local"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/wendylabsinc/wendy/go/internal/agent/cdi"
	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

const helloCDI = "wendy.sh/test=hello"

// useAddonSpec points the agent at a spec directory where one add-on provides
// wendy.sh/test with the given devices, or at an empty one.
func useAddonSpec(t *testing.T, devices ...string) {
	t.Helper()
	old := cdi.AddonSpecDir
	cdi.AddonSpecDir = t.TempDir()
	t.Cleanup(func() { cdi.AddonSpecDir = old })
	if len(devices) == 0 {
		return
	}
	if err := os.Mkdir(filepath.Join(cdi.AddonSpecDir, "wendy.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	spec := `{"cdiVersion":"0.6.0","kind":"wendy.sh/test","devices":[` + strings.Join(devices, ",") + `]}`
	if err := os.WriteFile(filepath.Join(cdi.AddonSpecDir, "wendy.sh", "test.json"), []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
}

// useOldImage stands in for an OS image without driver device support.
func useOldImage(t *testing.T) {
	t.Helper()
	useAddonSpec(t)
	cdi.AddonSpecDir = filepath.Join(cdi.AddonSpecDir, "missing")
}

func addonDevice(name, edits string) string {
	return `{"name":"` + name + `","containerEdits":{` + edits + `}}`
}

func addonNodes(paths ...string) string {
	nodes := make([]string, len(paths))
	for i, path := range paths {
		nodes[i] = `{"path":"` + path + `"}`
	}
	return `"deviceNodes":[` + strings.Join(nodes, ",") + `]`
}

func deviceApp(names ...string) *appconfig.AppConfig {
	return &appconfig.AppConfig{AppID: "com.example.device", Entitlements: []appconfig.Entitlement{
		{Type: appconfig.EntitlementDevice, CDI: names},
	}}
}

func deviceLabels(names ...string) map[string]string {
	return appconfig.BuildEntitlementAnnotations(deviceApp(names...).Entitlements)
}

func hostNumbers(t *testing.T, path string) (int64, int64) {
	t.Helper()
	major, minor, err := localoci.ResolveDeviceNode(path, "c", true)
	if err != nil {
		t.Skipf("no %s on this host: %v", path, err)
	}
	return major, minor
}

func addonSpecJSON(t *testing.T, spec *localoci.Spec) string {
	t.Helper()
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// createdAddonSpec is the spec an app requesting hello gets at create.
func createdAddonSpec(t *testing.T) *localoci.Spec {
	t.Helper()
	spec := localoci.DefaultSpec("/rootfs", nil)
	if err := applyAddonCDI(spec, deviceApp(helloCDI)); err != nil {
		t.Fatalf("applyAddonCDI: %v", err)
	}
	return spec
}

func savedAddonSpec(t *testing.T, store *deviceSpecStore) *localoci.Spec {
	t.Helper()
	var spec localoci.Spec
	if err := json.Unmarshal(store.record.Spec.GetValue(), &spec); err != nil {
		t.Fatal(err)
	}
	return &spec
}

// grantDevice adds a node the way another provisioner does.
func grantDevice(spec *localoci.Spec, path string, major, minor int64, access string) {
	spec.Linux.Devices = append(spec.Linux.Devices, localoci.LinuxDevice{Path: path, Type: "c", Major: major, Minor: minor})
	spec.Linux.Resources.Devices = append(spec.Linux.Resources.Devices,
		localoci.LinuxDeviceCgroup{Allow: true, Type: "c", Major: new(major), Minor: new(minor), Access: access})
	localoci.RecordPinnedDevice(spec, path, "c", major, minor)
}

func accessTo(spec *localoci.Spec, major, minor int64) []string {
	var access []string
	for _, r := range spec.Linux.Resources.Devices {
		if r.Allow && r.Major != nil && *r.Major == major && r.Minor != nil && *r.Minor == minor {
			access = append(access, r.Access)
		}
	}
	return access
}

func devicePaths(spec *localoci.Spec) []string {
	var paths []string
	for _, d := range spec.Linux.Devices {
		paths = append(paths, d.Path)
	}
	return paths
}

func requireAddonUnavailable(t *testing.T, err error, message string) {
	t.Helper()
	if !errors.Is(err, ErrDeviceUnavailable) || classifyStartError(err) != exitReasonDeviceUnavailable {
		t.Fatalf("err = %v; want ErrDeviceUnavailable", err)
	}
	if want := "device unavailable: CDI device " + message; err.Error() != want {
		t.Errorf("message = %q\nwant      %q", err, want)
	}
}

const (
	addonGoneMessage = helloCDI + " is not available: no active driver add-on provides wendy.sh/test; is the driver add-on installed and its hardware present?"
	oldImageMessage  = helloCDI + " is not available: this WendyOS image does not support driver devices; update the OS (wendy os update)"
)

func TestApplyAddonCDIUnavailable(t *testing.T) {
	hostNumbers(t, "/dev/null")
	const undeclared = " is not available: the add-on declares no such device, or none is present; is the driver add-on installed and its hardware present?"
	hello := addonDevice("hello", addonNodes("/dev/null"))
	gone := addonDevice("gone", addonNodes("/dev/wendyos_absent"))
	config := addonDevice("config", `"env":["A=1"]`)
	for name, tc := range map[string]struct {
		setup     func(t *testing.T)
		cdi, want string
	}{
		"no add-on":           {func(t *testing.T) { useAddonSpec(t) }, helloCDI, addonGoneMessage},
		"old image":           {useOldImage, helloCDI, oldImageMessage},
		"device not declared": {func(t *testing.T) { useAddonSpec(t, hello) }, "wendy.sh/test=hello9", "wendy.sh/test=hello9" + undeclared},
		"all with none present": {
			func(t *testing.T) { useAddonSpec(t, gone) }, "wendy.sh/test=all", "wendy.sh/test=all" + undeclared,
		},
		"named node absent": {
			func(t *testing.T) { useAddonSpec(t, hello, gone) }, "wendy.sh/test=gone",
			"wendy.sh/test=gone is not available: stat /dev/wendyos_absent: no such file or directory; is the driver add-on installed and its hardware present?",
		},
		"node of another type": {
			func(t *testing.T) {
				useAddonSpec(t, addonDevice("hello", `"deviceNodes":[{"path":"/dev/null","type":"b"}]`))
			}, helloCDI,
			helloCDI + " is not available: /dev/null is not a b device node; is the driver add-on installed and its hardware present?",
		},
		// It would make "all" succeed with no hardware present.
		"device without nodes": {
			func(t *testing.T) { useAddonSpec(t, gone, config) }, "wendy.sh/test=all",
			`wendy.sh/test=all is not available: the add-on's CDI spec is invalid: device "config" has no device nodes; is the driver add-on installed and its hardware present?`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			tc.setup(t)
			requireAddonUnavailable(t, applyAddonCDI(localoci.DefaultSpec("rootfs", nil), deviceApp(tc.cdi)), tc.want)
		})
	}
}

// Apps without a device entitlement never look for the add-on specs.
func TestApplyAddonCDIWithoutDeviceEntitlementIsNoop(t *testing.T) {
	useOldImage(t)
	spec := localoci.DefaultSpec("rootfs", nil)
	before := addonSpecJSON(t, spec)
	app := &appconfig.AppConfig{AppID: "com.example.plain", Entitlements: []appconfig.Entitlement{{Type: appconfig.EntitlementGPU}}}
	if err := applyAddonCDI(spec, app); err != nil {
		t.Fatal(err)
	}
	if got := addonSpecJSON(t, spec); got != before {
		t.Errorf("spec changed:\n%s\nwant:\n%s", got, before)
	}
}

func TestApplyAddonCDIAppAndServiceNameTheSameDevice(t *testing.T) {
	major, minor := hostNumbers(t, "/dev/null")
	useAddonSpec(t, addonDevice("hello", addonNodes("/dev/null")))
	device := deviceApp(helloCDI).Entitlements
	app := &appconfig.AppConfig{AppID: "com.example.app", Entitlements: device,
		Services: map[string]*appconfig.ServiceConfig{"web": {Context: ".", Entitlements: device}}}
	if err := app.Validate(); err != nil {
		t.Fatal(err)
	}
	spec := localoci.DefaultSpec("rootfs", nil)
	if err := applyAddonCDI(spec, &appconfig.AppConfig{Entitlements: app.ContainerEntitlements(app.Services["web"])}); err != nil {
		t.Fatal(err)
	}
	if access := accessTo(spec, major, minor); len(spec.Linux.Devices) != 1 || !slices.Equal(access, []string{"rwm"}) {
		t.Errorf("devices %v, access %v; want one grant", devicePaths(spec), access)
	}
}

// Both devices are absent, so the error shows which one is granted first. It
// must be the entitlement's: see the applyAddonCDI call in createContainer.
func TestCreateContainerGrantsAddonDevicesAfterEntitlements(t *testing.T) {
	useAddonSpec(t)
	c := addonCreateClient(t)
	validate := func(entitlements ...appconfig.Entitlement) error {
		req := &agentpb.CreateContainerRequest{AppName: "com.example.app", ImageName: "app:latest"}
		return c.createContainer(context.Background(), req, &appconfig.AppConfig{AppID: "com.example.app", Entitlements: entitlements}, nil, true)
	}
	device := deviceApp(helloCDI).Entitlements[0]
	err := validate(device, appconfig.Entitlement{Type: appconfig.EntitlementSerial, Device: "ttyUSB9999"})
	if err == nil || !strings.Contains(err.Error(), "applying entitlements") {
		t.Errorf("err = %v; want the serial entitlement's error", err)
	}
	requireAddonUnavailable(t, validate(device), addonGoneMessage)
}

// addonCreateClient holds one image without layers, enough to prepare a create.
func addonCreateClient(t *testing.T) *Client {
	t.Helper()
	blobs, err := local.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(mediaType string, value any) ocispec.Descriptor {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		desc := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(raw), Size: int64(len(raw))}
		if err := content.WriteBlob(context.Background(), blobs, desc.Digest.String(), bytes.NewReader(raw), desc); err != nil {
			t.Fatal(err)
		}
		return desc
	}
	config := write(ocispec.MediaTypeImageConfig, ocispec.Image{
		Platform: ocispec.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH},
		RootFS:   ocispec.RootFS{Type: "layers"},
	})
	manifest := write(ocispec.MediaTypeImageManifest, ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: config})
	remote, err := containerd.New("", containerd.WithServices(
		containerd.WithContainerStore(ros2TestContainerStore{}),
		containerd.WithContentStore(blobs),
		containerd.WithImageStore(oneImageStore{image: images.Image{Name: normalizeImageName("app:latest"), Target: manifest}}),
	))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remote.Close() })
	return &Client{client: remote, namespace: "wendy-test", logger: zap.NewNop()}
}

func TestAddonCDIRefreshFollowsChangedSpec(t *testing.T) {
	nullMajor, nullMinor := hostNumbers(t, "/dev/null")
	zeroMajor, zeroMinor := hostNumbers(t, "/dev/zero")
	created := addonNodes("/dev/null") + `,"env":["HELLO=1"]`
	for name, tc := range map[string]struct {
		updated, env           string
		nullAccess, zeroAccess []string
	}{
		"path":        {addonNodes("/dev/zero") + `,"env":["HELLO=1"]`, "HELLO=1", nil, []string{"rwm"}},
		"permissions": {`"deviceNodes":[{"path":"/dev/null","permissions":"r"}],"env":["HELLO=1"]`, "HELLO=1", []string{"r"}, nil},
		"env":         {addonNodes("/dev/null") + `,"env":["HELLO=2"]`, "HELLO=2", []string{"rwm"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			useAddonSpec(t, addonDevice("hello", created))
			raw := strings.Replace(addonSpecJSON(t, createdAddonSpec(t)), "{", `{"domainname":"kept",`, 1)
			client, ctr, store := loadDeviceSpecContainer(t, []byte(raw))

			useAddonSpec(t, addonDevice("hello", tc.updated))
			if err := client.refreshAddonCDIForStart(context.Background(), ctr, "app", deviceLabels(helloCDI)); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(store.masks, []string{"spec"}) {
				t.Errorf("update masks = %v; want only the spec", store.masks)
			}
			saved, want := savedAddonSpec(t, store), createdAddonSpec(t)
			if got, want := addonSpecJSON(t, saved), addonSpecJSON(t, want); got != want {
				t.Errorf("saved spec:\n%s\nwant a new container's:\n%s", got, want)
			}
			null, zero := accessTo(saved, nullMajor, nullMinor), accessTo(saved, zeroMajor, zeroMinor)
			if !slices.Equal(null, tc.nullAccess) || !slices.Equal(zero, tc.zeroAccess) || !slices.Contains(saved.Process.Env, tc.env) {
				t.Errorf("access to null %v, to zero %v, env %v; want %v, %v and %s", null, zero, saved.Process.Env, tc.nullAccess, tc.zeroAccess, tc.env)
			}
			if !strings.Contains(string(store.record.Spec.GetValue()), `"domainname":"kept"`) {
				t.Error("a field the agent does not model was dropped")
			}
		})
	}
}

func TestAddonCDIRefreshRejectsCorruptGrant(t *testing.T) {
	hostNumbers(t, "/dev/null")
	hostNumbers(t, "/dev/zero")
	useAddonSpec(t, addonDevice("hello", addonNodes("/dev/null")+`,"env":["HELLO=1"]`))
	spec := createdAddonSpec(t)
	useAddonSpec(t, addonDevice("hello", addonNodes("/dev/zero")+`,"env":["HELLO=2"]`))
	record := spec.Annotations[cdi.AddonEditsAnnotation]
	for _, raw := range []string{
		"", "{", "null", "{}", `{"nodes":[]}`, `{"nodes":[{}]}`,
		strings.Replace(record, "/dev/null", "/dev/unknown", 1),
		strings.Replace(record, "rwm", "r", 1),
	} {
		spec.Annotations[cdi.AddonEditsAnnotation] = raw
		before := addonSpecJSON(t, spec)
		client, ctr, store := loadDeviceSpecContainer(t, []byte(before))
		err := client.refreshAddonCDIForStart(context.Background(), ctr, "app", deviceLabels(helloCDI))
		if !errors.Is(err, ErrDeviceUnavailable) || !strings.Contains(err.Error(), "deploy the app again") {
			t.Errorf("record %q: got %v, want device unavailable with redeploy advice", raw, err)
		}
		if store.masks != nil || string(store.record.Spec.GetValue()) != before {
			t.Errorf("record %q: rewrote stored grant", raw)
		}
	}
}

func TestAddonCDIRefreshRefusesWhenUnavailable(t *testing.T) {
	hostNumbers(t, "/dev/null")
	for name, tc := range map[string]struct {
		setup func(t *testing.T)
		want  string
	}{
		"add-on removed": {func(t *testing.T) { useAddonSpec(t) }, addonGoneMessage},
		"old image":      {useOldImage, oldImageMessage},
	} {
		t.Run(name, func(t *testing.T) {
			useAddonSpec(t, addonDevice("hello", addonNodes("/dev/null")))
			client, ctr, store := loadDeviceSpecContainer(t, []byte(addonSpecJSON(t, createdAddonSpec(t))))
			tc.setup(t)
			requireAddonUnavailable(t, client.refreshAddonCDIForStart(context.Background(), ctr, "app", deviceLabels(helloCDI)), tc.want)
			if store.masks != nil {
				t.Errorf("the stored spec was rewritten (masks %v)", store.masks)
			}
		})
	}
}

// An agent that does not know the entitlement stores it without its names.
func TestAddonCDIRefreshRefusesAnEntitlementWithoutNames(t *testing.T) {
	useAddonSpec(t, addonDevice("hello", addonNodes("/dev/null")))
	client, ctr, store := loadDeviceSpecContainer(t, []byte(addonSpecJSON(t, localoci.DefaultSpec("/rootfs", nil))))
	err := client.refreshAddonCDIForStart(context.Background(), ctr, "app", deviceLabels())
	if !errors.Is(err, ErrDeviceUnavailable) || !strings.Contains(err.Error(), "deploy the app again") {
		t.Errorf("err = %v; want ErrDeviceUnavailable and to deploy the app again", err)
	}
	if store.masks != nil {
		t.Errorf("the stored spec was rewritten (masks %v)", store.masks)
	}
}

func TestAddonCDIRefreshUnchangedGrantWritesNothing(t *testing.T) {
	hostNumbers(t, "/dev/null")
	zeroMajor, zeroMinor := hostNumbers(t, "/dev/zero")
	useAddonSpec(t, addonDevice("hello", addonNodes("/dev/null")+`,"env":["HELLO=1"]`))
	spec := createdAddonSpec(t)
	// A grant made after the add-on's, as a start can add one.
	grantDevice(spec, "/dev/zero", zeroMajor, zeroMinor, "rw")
	spec.Process.Env = append(spec.Process.Env, "LATER=1")
	client, ctr, store := loadDeviceSpecContainer(t, []byte(addonSpecJSON(t, spec)))

	if err := client.refreshAddonCDIForStart(context.Background(), ctr, "app", deviceLabels(helloCDI)); err != nil {
		t.Fatal(err)
	}
	if store.masks != nil {
		t.Errorf("an unchanged grant was written (masks %v)", store.masks)
	}
}

func TestAddonCDIRefreshLeavesOtherAppsAlone(t *testing.T) {
	useOldImage(t)
	client, ctr, store := loadDeviceSpecContainer(t, []byte(addonSpecJSON(t, localoci.DefaultSpec("/rootfs", nil))))
	for _, labels := range []map[string]string{nil, gpuLabels, {"sh.wendy/entitlement.camera": ""}} {
		if err := client.refreshAddonCDIForStart(context.Background(), ctr, "app", labels); err != nil {
			t.Errorf("labels %v: %v", labels, err)
		}
	}
	if store.masks != nil {
		t.Errorf("the stored spec was rewritten (masks %v)", store.masks)
	}
}

// The stored grant may name a device the add-on no longer declares, so a start
// that cannot read or replace it is refused.
func TestAddonCDIRefreshRefusesAnUnusableRecord(t *testing.T) {
	hostNumbers(t, "/dev/null")
	useAddonSpec(t, addonDevice("hello", addonNodes("/dev/null")))
	for name, raw := range map[string]string{"undecodable": `{"linux":`, "without a device policy": `{"linux":{}}`} {
		client, ctr, _ := loadDeviceSpecContainer(t, []byte(raw))
		if err := client.refreshAddonCDIForStart(context.Background(), ctr, "app", deviceLabels(helloCDI)); err == nil {
			t.Errorf("%s: started", name)
		}
	}

	client, ctr, store := loadDeviceSpecContainer(t, []byte(addonSpecJSON(t, localoci.DefaultSpec("/rootfs", nil))))
	store.updateErr = errors.New("disk full")
	if err := client.refreshAddonCDIForStart(context.Background(), ctr, "app", deviceLabels(helloCDI)); !errors.Is(err, store.updateErr) {
		t.Errorf("err = %v; want the failed write", err)
	}
}

// startStoredApp starts an app from its stored spec and labels, which must stop
// the start before it needs a running containerd.
func startStoredApp(t *testing.T, raw string, labels map[string]string) (*deviceSpecStore, error) {
	t.Helper()
	store := &deviceSpecStore{record: containers.Container{
		ID: "device-probe", Labels: labels,
		Spec: &anypb.Any{TypeUrl: "types.containerd.io/opencontainers/runtime-spec/1/Spec", Value: []byte(raw)},
	}}
	remote, err := containerd.New("", containerd.WithServices(containerd.WithContainerStore(startPathStore{store})))
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	c := &Client{client: remote, namespace: "wendy-test", logger: zap.NewNop()}
	_, err = c.StartContainer(context.Background(), "device-probe", "", nil)
	return store, err
}

func TestStartContainerRefusesAnUnavailableAddonDevice(t *testing.T) {
	hostNumbers(t, "/dev/null")
	useAddonSpec(t, addonDevice("hello", addonNodes("/dev/null")))
	raw := addonSpecJSON(t, createdAddonSpec(t))
	useAddonSpec(t)
	labels := wendyLabels("device-probe", "", "1", nil, deviceApp(helloCDI).Entitlements, "", nil)
	// Without the refusal the start would stop here instead, with another error.
	labels[labelKeySerialIdentities] = "invalid-json"

	store, err := startStoredApp(t, raw, labels)
	requireAddonUnavailable(t, err, addonGoneMessage)
	if got := store.record.Labels[labelKeyExitReason]; got != exitReasonDeviceUnavailable {
		t.Errorf("recorded reason = %q; want %q", got, exitReasonDeviceUnavailable)
	}
}

// Later steps write the stored spec back, so they must read it after the refresh.
func TestStartContainerKeepsTheRefreshedAddonDevices(t *testing.T) {
	withoutHostAccelerators(t)
	hostNumbers(t, "/dev/null")
	hostNumbers(t, "/dev/zero")
	useAddonSpec(t, addonDevice("hello", addonNodes("/dev/null")))
	spec := createdAddonSpec(t)
	// The accelerator refresh, a later step, stops the start over this node.
	localoci.RecordPinnedDevice(spec, "/dev/wendyos_absent", "c", 188, 9999)
	raw := addonSpecJSON(t, spec)
	useAddonSpec(t, addonDevice("hello", addonNodes("/dev/zero")))
	labels := wendyLabels("device-probe", "", "1", nil,
		append(deviceApp(helloCDI).Entitlements, appconfig.Entitlement{Type: appconfig.EntitlementGPU}), "", nil)

	store, err := startStoredApp(t, raw, labels)
	if err == nil || !strings.Contains(err.Error(), "/dev/wendyos_absent") {
		t.Fatalf("err = %v; want the refusal over /dev/wendyos_absent", err)
	}
	if got := devicePaths(savedAddonSpec(t, store)); !slices.Equal(got, []string{"/dev/zero"}) {
		t.Errorf("saved devices = %v; want [/dev/zero]", got)
	}
}

// startGPUAndDeviceApp runs both start-time device refreshes on a stored spec.
func startGPUAndDeviceApp(t *testing.T, raw string) *localoci.Spec {
	t.Helper()
	labels := deviceLabels(helloCDI)
	maps.Copy(labels, gpuLabels)
	client, ctr, store := loadDeviceSpecContainer(t, []byte(raw))
	if err := client.refreshAddonCDIForStart(context.Background(), ctr, "app", labels); err != nil {
		t.Fatal(err)
	}
	if err := client.refreshAcceleratorAccessForStart(context.Background(), ctr, "app", labels); err != nil {
		t.Fatal(err)
	}
	return savedAddonSpec(t, store)
}

// Device numbers can move between devices at a reboot. The add-on's read-only
// access and the other grant's rw must follow their own device.
func TestAddonCDIRefreshKeepsRenumberedDevicesApart(t *testing.T) {
	withoutHostAccelerators(t)
	nullMajor, nullMinor := hostNumbers(t, "/dev/null")
	zeroMajor, zeroMinor := hostNumbers(t, "/dev/zero")
	useAddonSpec(t, addonDevice("hello", `"deviceNodes":[{"path":"/dev/null","permissions":"r"}]`))

	swapped := createdAddonSpec(t)
	grantDevice(swapped, "/dev/zero", zeroMajor, zeroMinor, "rw")
	nullNum, zeroNum := strconv.FormatInt(nullMinor, 10), strconv.FormatInt(zeroMinor, 10)
	swap := strings.NewReplacer(
		`"minor":`+nullNum, `"minor":`+zeroNum, `"minor":`+zeroNum, `"minor":`+nullNum,
		`\"minor\":`+nullNum, `\"minor\":`+zeroNum, `\"minor\":`+zeroNum, `\"minor\":`+nullNum).Replace
	// An earlier start updated the add-on's number but could not the other's.
	half := createdAddonSpec(t)
	grantDevice(half, "/dev/zero", nullMajor, nullMinor, "rw")

	for name, raw := range map[string]string{
		"numbers swapped":         swap(addonSpecJSON(t, swapped)),
		"only one was updated":    addonSpecJSON(t, half),
		"only the add-on's moved": swap(addonSpecJSON(t, half)),
	} {
		t.Run(name, func(t *testing.T) {
			saved := startGPUAndDeviceApp(t, raw)
			null, zero := accessTo(saved, nullMajor, nullMinor), accessTo(saved, zeroMajor, zeroMinor)
			if !slices.Equal(null, []string{"r"}) || !slices.Equal(zero, []string{"rw"}) {
				t.Errorf("access to /dev/null %v, to /dev/zero %v; want [r] and [rw]", null, zero)
			}
		})
	}
}

// The accelerator refresh completes the pin record from the device entries; a
// node the add-on stops declaring must not stay pinned through that.
func TestAddonCDIRefreshLeavesNoPinBehind(t *testing.T) {
	withoutHostAccelerators(t)
	fullMajor, fullMinor := hostNumbers(t, "/dev/full")
	hostNumbers(t, "/dev/zero")
	useAddonSpec(t, addonDevice("hello", addonNodes("/dev/null", "/dev/zero")))
	spec := createdAddonSpec(t)
	spec.Linux.Devices = append(spec.Linux.Devices, localoci.LinuxDevice{Path: "/dev/full", Type: "c", Major: fullMajor, Minor: fullMinor})
	completed := addonSpecJSON(t, startGPUAndDeviceApp(t, addonSpecJSON(t, spec)))
	if !strings.Contains(completed, `\"path\":\"/dev/full\"`) {
		t.Fatalf("the accelerator refresh did not complete the pin record: %s", completed)
	}

	useAddonSpec(t, addonDevice("hello", addonNodes("/dev/null")))
	saved := startGPUAndDeviceApp(t, completed)
	if pin, ok := localoci.LookupPinnedDevice(saved, "/dev/zero"); ok {
		t.Errorf("/dev/zero is still pinned: %+v", pin)
	}
	if got := devicePaths(saved); !slices.Equal(got, []string{"/dev/full", "/dev/null"}) {
		t.Errorf("devices = %v; want /dev/full and /dev/null", got)
	}
}

// The serial refresh moves a re-enumerated adapter's mount and rule but not its
// pin, so the accelerator refresh would refuse the app over the old node.
func TestDeviceAppStartsAfterItsSerialAdapterMoved(t *testing.T) {
	major, minor := hostNumbers(t, "/dev/null")
	stubAcceleratorAccess(t, func(*localoci.Spec) []string {
		t.Error("the accelerator refresh ran for a serial and device app")
		return nil
	})
	useAddonSpec(t, addonDevice("hello", addonNodes("/dev/null")))
	spec := localoci.DefaultSpec("/rootfs", nil)
	spec.Mounts = append(spec.Mounts, localoci.Mount{Destination: "/dev/ttyUSB9999", Source: "/dev/ttyUSB0", Type: "bind"})
	localoci.RecordPinnedDevice(spec, "/dev/ttyUSB9999", "c", 188, 9999)
	client, ctr, store := loadDeviceSpecContainer(t, []byte(addonSpecJSON(t, spec)))
	labels := appconfig.BuildEntitlementAnnotations(append(deviceApp(helloCDI).Entitlements,
		appconfig.Entitlement{Type: appconfig.EntitlementSerial, Device: "ttyUSB9999"}))

	if err := client.refreshAddonCDIForStart(context.Background(), ctr, "app", labels); err != nil {
		t.Fatal(err)
	}
	if err := client.refreshAcceleratorAccessForStart(context.Background(), ctr, "app", labels); err != nil {
		t.Fatal(err)
	}
	if access := accessTo(savedAddonSpec(t, store), major, minor); !slices.Equal(access, []string{"rwm"}) {
		t.Errorf("access to the add-on's device = %v; want [rwm]", access)
	}
}
