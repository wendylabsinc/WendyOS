package containerd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/agent/avahibridge"
	"github.com/wendylabsinc/wendy/go/internal/agent/dbusproxy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

type recordingProxyManager struct {
	uids    []uint32
	started []string
	stopped []string
	dir     string
	err     error
}

func (m *recordingProxyManager) Start(_ context.Context, appID string, uid uint32) (string, error) {
	m.uids = append(m.uids, uid)
	m.started = append(m.started, appID)
	if m.err != nil {
		return "", m.err
	}
	if m.dir != "" {
		return m.dir, nil
	}
	return dbusproxy.SocketDir(appID), nil
}

func (m *recordingProxyManager) Stop(appID string) error {
	m.stopped = append(m.stopped, appID)
	return nil
}

func (m *recordingProxyManager) StopAll() {}

func TestEnsureDBusProxyForStartRecreatesPersistedProxy(t *testing.T) {
	proxy := &recordingProxyManager{}
	client := &Client{logger: zap.NewNop(), proxyManager: proxy}
	mounts := []specs.Mount{{
		Destination: "/var/run/dbus",
		Source:      dbusproxy.SocketDir("rumble_ui"),
		Type:        "bind",
	}}

	started, err := client.ensureDBusProxyForStart(context.Background(), "rumble_ui", mounts, 1234)
	if err != nil {
		t.Fatalf("ensureDBusProxyForStart() error = %v", err)
	}
	if !started {
		t.Fatal("ensureDBusProxyForStart() started = false, want true")
	}
	if !reflect.DeepEqual(proxy.started, []string{"rumble_ui"}) {
		t.Fatalf("proxy starts = %v, want [rumble_ui]", proxy.started)
	}
}

func TestEnsureDBusProxyForStartRejectsMissingManager(t *testing.T) {
	client := clientWithoutDBusProxy()
	mounts := []specs.Mount{{
		Destination: "/var/run/dbus",
		Source:      dbusproxy.SocketDir("rumble_ui"),
		Type:        "bind",
	}}

	if _, err := client.ensureDBusProxyForStart(context.Background(), "rumble_ui", mounts, 1234); err == nil {
		t.Fatal("ensureDBusProxyForStart() error = nil, want missing proxy manager error")
	}
}

func TestEnsureDBusProxyForStartIgnoresContainersWithoutBluetoothMount(t *testing.T) {
	proxy := &recordingProxyManager{}
	client := &Client{logger: zap.NewNop(), proxyManager: proxy}

	started, err := client.ensureDBusProxyForStart(context.Background(), "plain", nil, 1234)
	if err != nil {
		t.Fatalf("ensureDBusProxyForStart() error = %v", err)
	}
	if started || len(proxy.started) != 0 {
		t.Fatalf("non-Bluetooth start unexpectedly touched proxy: started=%v calls=%v", started, proxy.started)
	}
}

func TestEnsureDBusProxyForStartYieldsAvahiMount(t *testing.T) {
	// B2 device proof 2026-09-29: an avahi-sourced /var/run/dbus mount
	// reached the Bluetooth mismatch error and wedged container start.
	// The Bluetooth handler must yield (false, nil); ensureAvahiForStart
	// owns these mounts.
	proxy := &recordingProxyManager{}
	client := &Client{logger: zap.NewNop(), proxyManager: proxy}
	mounts := []specs.Mount{{
		Destination: "/var/run/dbus",
		Source:      avahibridge.ProxySocketDir("com.example.go-time-web"),
		Type:        "bind",
	}}

	started, err := client.ensureDBusProxyForStart(context.Background(), "com.example.go-time-web", mounts, 1234)
	if err != nil {
		t.Fatalf("ensureDBusProxyForStart() error = %v, want nil (avahi mount)", err)
	}
	if started || len(proxy.started) != 0 {
		t.Fatalf("avahi mount unexpectedly touched Bluetooth proxy: started=%v calls=%v", started, proxy.started)
	}
}

func TestRestoreDBusProxyForRunningTaskAfterAgentRestart(t *testing.T) {
	proxy := &recordingProxyManager{}
	client := &Client{logger: zap.NewNop(), proxyManager: proxy}
	mounts := []specs.Mount{{
		Destination: "/var/run/dbus",
		Source:      dbusproxy.SocketDir("rumble_ui"),
		Type:        "bind",
	}}

	started, err := client.restoreDBusProxyForRunningTask(context.Background(), "rumble_ui", true, mounts, 1234)
	if err != nil {
		t.Fatalf("restoreDBusProxyForRunningTask() error = %v", err)
	}
	if !started || !reflect.DeepEqual(proxy.started, []string{"rumble_ui"}) || !reflect.DeepEqual(proxy.uids, []uint32{1234}) {
		t.Fatalf("running task proxy restore = started %v, calls %v", started, proxy.started)
	}

	started, err = client.restoreDBusProxyForRunningTask(context.Background(), "stopped", false, mounts, 1234)
	if err != nil || started || len(proxy.started) != 1 {
		t.Fatalf("stopped task unexpectedly restored proxy: started=%v calls=%v err=%v", started, proxy.started, err)
	}
}

func TestEnsureDBusProxyForStartYieldsLegacyAvahiMount(t *testing.T) {
	name := "sh.wendy.cloudv2.validation"
	proxy := &recordingProxyManager{}
	client := &Client{logger: zap.NewNop(), proxyManager: proxy}
	mounts := []specs.Mount{{Destination: "/var/run/dbus", Source: filepath.Join("/run/wendy/avahi", name, "proxy"), Type: "bind"}}
	started, err := client.ensureDBusProxyForStart(context.Background(), name, mounts, 1234)
	if err != nil || started || len(proxy.started) != 0 {
		t.Fatalf("legacy private Avahi mount routed to Bluetooth: started=%v err=%v calls=%v", started, err, proxy.started)
	}
}

func TestEnsureAvahiForStartRequiresManagerForPersistedMounts(t *testing.T) {
	name := "sh.wendy.cloudv2.validation"
	for _, source := range []string{
		avahibridge.ProxySocketDir(name),
		filepath.Join("/run/wendy/avahi", name, "proxy"),
	} {
		client := &Client{logger: zap.NewNop()}
		mounts := []specs.Mount{{Destination: "/var/run/dbus", Source: source, Type: "bind"}}
		prepared, err := client.ensureAvahiForStart(context.Background(), name, mounts, 1234)
		if err == nil || prepared {
			t.Fatalf("persisted Avahi mount %q bypassed preparation: prepared=%v err=%v", source, prepared, err)
		}
	}
}

func TestCaptureAndRefreshSerialIdentityAfterRenumber(t *testing.T) {
	origGlob := globSerialByID
	origEval := evalSerialPath
	origStat := statSerialPath
	defer func() {
		globSerialByID = origGlob
		evalSerialPath = origEval
		statSerialPath = origStat
	}()

	globSerialByID = func(string) ([]string, error) {
		return []string{"/dev/serial/by-id/usb-Espressif_display-if00"}, nil
	}
	evalSerialPath = func(path string) (string, error) {
		switch path {
		case "/dev/serial/by-id/usb-Espressif_display-if00":
			return "/dev/ttyACM0", nil
		default:
			return "", errors.New("unexpected path")
		}
	}
	statSerialPath = func(path string) (int64, int64, error) {
		if path == "/dev/ttyACM0" {
			return 166, 0, nil
		}
		return 0, 0, errors.New("not found")
	}

	identities := captureSerialIdentities([]appconfig.Entitlement{{
		Type:   appconfig.EntitlementSerial,
		Device: "ttyACM0",
	}})
	if got := identities["ttyACM0"]; got != "usb-Espressif_display-if00" {
		t.Fatalf("captured identity = %q, want usb-Espressif_display-if00", got)
	}

	// The same USB device is now ttyACM1. The container destination stays
	// ttyACM0 for compatibility, while its host source and cgroup minor move.
	evalSerialPath = func(path string) (string, error) {
		if path == "/dev/serial/by-id/usb-Espressif_display-if00" {
			return "/dev/ttyACM1", nil
		}
		return "", errors.New("unexpected path")
	}
	statSerialPath = func(path string) (int64, int64, error) {
		if path == "/dev/ttyACM1" {
			return 166, 1, nil
		}
		return 0, 0, errors.New("not found")
	}
	major, oldMinor := int64(166), int64(0)
	spec := &specs.Spec{
		Mounts: []specs.Mount{{
			Destination: "/dev/ttyACM0",
			Source:      "/dev/ttyACM0",
			Type:        "bind",
		}},
		Linux: &specs.Linux{
			Resources: &specs.LinuxResources{
				Devices: []specs.LinuxDeviceCgroup{{
					Allow:  true,
					Type:   "c",
					Major:  &major,
					Minor:  &oldMinor,
					Access: "rw",
				}},
			},
		},
	}

	changed, err := refreshSerialMountsForStart(spec, identities)
	if err != nil {
		t.Fatalf("refreshSerialMountsForStart() error = %v", err)
	}
	if !changed {
		t.Fatal("refreshSerialMountsForStart() changed = false, want true")
	}
	if got := spec.Mounts[0].Source; got != "/dev/ttyACM1" {
		t.Fatalf("mount source = %q, want /dev/ttyACM1", got)
	}
	if got := spec.Mounts[0].Destination; got != "/dev/ttyACM0" {
		t.Fatalf("mount destination = %q, want stable /dev/ttyACM0", got)
	}
	if got := *spec.Linux.Resources.Devices[0].Minor; got != 1 {
		t.Fatalf("cgroup minor = %d, want 1", got)
	}
}

func TestRefreshSerialMountsFailsClearlyWhenIdentityIsUnavailable(t *testing.T) {
	origStat := statSerialPath
	defer func() { statSerialPath = origStat }()
	statSerialPath = func(string) (int64, int64, error) {
		return 0, 0, errors.New("not found")
	}
	spec := &specs.Spec{Mounts: []specs.Mount{{
		Destination: "/dev/ttyACM0",
		Source:      "/dev/ttyACM0",
		Type:        "bind",
	}}}

	if _, err := refreshSerialMountsForStart(spec, nil); err == nil {
		t.Fatal("refreshSerialMountsForStart() error = nil, want missing stable identity error")
	}
}

func TestRefreshSerialMountsWithoutIdentityKeepsCompatibleExistingPath(t *testing.T) {
	origStat := statSerialPath
	defer func() { statSerialPath = origStat }()
	statSerialPath = func(path string) (int64, int64, error) {
		if path != "/dev/ttyUSB0" {
			return 0, 0, errors.New("unexpected path")
		}
		return 188, 0, nil
	}
	spec := &specs.Spec{Mounts: []specs.Mount{{
		Destination: "/dev/ttyUSB0",
		Source:      "/dev/ttyUSB0",
		Type:        "bind",
	}}}

	changed, err := refreshSerialMountsForStart(spec, nil)
	if err != nil {
		t.Fatalf("refreshSerialMountsForStart() error = %v", err)
	}
	if changed {
		t.Fatal("refreshSerialMountsForStart() changed = true, want unchanged fallback path")
	}
}

func TestAvahiRequiresActualPrivateNamespace(t *testing.T) {
	host := filepath.Join(t.TempDir(), "host")
	private := filepath.Join(t.TempDir(), "private")
	if err := os.WriteFile(host, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(private, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateAvahiNamespace(host, host); err == nil {
		t.Fatal("host namespace accepted")
	}
	if err := validateAvahiNamespace(private, host); err != nil {
		t.Fatalf("private bridge namespace rejected: %v", err)
	}
	if err := validateAvahiNamespace(private+"-missing", host); err == nil {
		t.Fatal("missing task namespace accepted")
	}
}
