package containerd

import (
	"errors"
	"slices"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// earlierIsolationSpec is the part of a saved spec that an agent before this
// policy wrote for a host-network camera app.
func earlierIsolationSpec() *specs.Spec {
	eperm := uint(1)
	return &specs.Spec{
		Mounts: []specs.Mount{
			{Destination: "/sys", Type: "bind", Source: "/sys", Options: []string{"rbind", "nosuid", "noexec", "nodev", "ro"}},
			{Destination: "/dev", Type: "bind", Source: "/dev", Options: []string{"rbind", "rw", "nosuid", "noexec"}},
			{Destination: "/data", Type: "bind", Source: "/var/lib/wendy/volumes/data", Options: []string{"rbind", "nosuid", "noexec"}},
		},
		Linux: &specs.Linux{Seccomp: &specs.LinuxSeccomp{
			DefaultAction: specs.ActAllow,
			Syscalls: []specs.LinuxSyscall{
				{Names: []string{"ptrace", "unshare"}, Action: specs.ActErrno, ErrnoRet: &eperm},
				{Names: []string{"clone"}, Action: specs.ActErrno, ErrnoRet: &eperm, Args: []specs.LinuxSeccompArg{
					{Index: 0, Value: 0x10000000, ValueTwo: 0x10000000, Op: specs.OpMaskedEqual},
				}},
			},
		}},
	}
}

func savedMountOptions(t *testing.T, spec *specs.Spec, destination string) []string {
	t.Helper()
	for _, m := range spec.Mounts {
		if m.Destination == destination {
			return m.Options
		}
	}
	t.Fatalf("no mount at %s", destination)
	return nil
}

func savedSeccompRule(spec *specs.Spec, syscall string) (specs.LinuxSyscall, bool) {
	for _, rule := range spec.Linux.Seccomp.Syscalls {
		if slices.Contains(rule.Names, syscall) {
			return rule, true
		}
	}
	return specs.LinuxSyscall{}, false
}

// A container outlives the agent that made it, so its saved spec is brought in
// line at the next start instead of waiting for a redeploy.
func TestRefreshIsolationPolicyTightensHostBindsInASavedSpec(t *testing.T) {
	spec := earlierIsolationSpec()
	if !refreshIsolationPolicy(spec, &appconfig.AppConfig{AppID: "com.example.app"}) {
		t.Fatal("a spec from an earlier agent was reported unchanged")
	}
	if got, want := savedMountOptions(t, spec, "/sys"), []string{"bind", "nosuid", "noexec", "nodev", "ro"}; !slices.Equal(got, want) {
		t.Errorf("/sys options = %v; want %v", got, want)
	}
	if got, want := savedMountOptions(t, spec, "/dev"), []string{"rbind", "ro", "nosuid", "noexec"}; !slices.Equal(got, want) {
		t.Errorf("/dev options = %v; want %v", got, want)
	}
	if got, want := savedMountOptions(t, spec, "/data"), []string{"rbind", "nosuid", "noexec"}; !slices.Equal(got, want) {
		t.Errorf("volume options = %v; want them untouched (%v)", got, want)
	}
	if refreshIsolationPolicy(spec, &appconfig.AppConfig{AppID: "com.example.app"}) {
		t.Error("a second pass changed the spec again")
	}
}

func TestRefreshIsolationPolicyRefusesClone3InASavedSpec(t *testing.T) {
	spec := earlierIsolationSpec()
	refreshIsolationPolicy(spec, &appconfig.AppConfig{AppID: "com.example.app"})
	rule, ok := savedSeccompRule(spec, "clone3")
	if !ok {
		t.Fatal("clone3 is still allowed")
	}
	if rule.Action != specs.ActErrno || len(rule.Args) != 0 || rule.ErrnoRet == nil || *rule.ErrnoRet != 38 {
		t.Fatalf("clone3 rule = %+v; want an unconditional ENOSYS (38)", rule)
	}
	if refreshIsolationPolicy(spec, &appconfig.AppConfig{AppID: "com.example.app"}) {
		t.Error("a second pass changed the spec again")
	}
}

// The build entitlement lifts the namespace rules; its profile no longer names
// unshare, and it must keep clone3 too.
func TestRefreshIsolationPolicyLeavesABuildProfileAlone(t *testing.T) {
	eperm := uint(1)
	spec := &specs.Spec{Linux: &specs.Linux{Seccomp: &specs.LinuxSeccomp{
		DefaultAction: specs.ActAllow,
		Syscalls:      []specs.LinuxSyscall{{Names: []string{"ptrace"}, Action: specs.ActErrno, ErrnoRet: &eperm}},
	}}}
	if refreshIsolationPolicy(spec, &appconfig.AppConfig{AppID: "com.example.app"}) {
		t.Fatal("a build-entitled spec was changed")
	}
	if _, ok := savedSeccompRule(spec, "clone3"); ok {
		t.Fatal("clone3 was refused in a build-entitled spec")
	}
}

// An app made by an earlier agent mounts wpa_supplicant's own control socket,
// which also terminates and reconfigures the daemon. Its next start mounts the
// agent's filtered socket at the same place instead.
func TestRefreshIsolationPolicyReplacesTheSupplicantSocketInASavedSpec(t *testing.T) {
	spec := &specs.Spec{Mounts: []specs.Mount{
		{Destination: "/run/wendy/nan/nan0", Type: "bind", Source: "/run/wpa_supplicant/nan0", Options: []string{"bind", "nosuid", "noexec", "ro"}},
		{Destination: "/var/lib/wendy/nan-clients/wa0123456789ab", Type: "bind", Source: "/var/lib/wendy/nan-clients/wa0123456789ab", Options: []string{"rbind", "nosuid", "noexec", "nodev", "rw"}},
	}}
	if !refreshIsolationPolicy(spec, &appconfig.AppConfig{AppID: "com.example.app"}) {
		t.Fatal("a spec mounting the supplicant's socket was reported unchanged")
	}
	for _, m := range spec.Mounts {
		if m.Source == "/run/wpa_supplicant/nan0" {
			t.Fatalf("the supplicant's socket is still mounted: %+v", m)
		}
	}
	got := spec.Mounts[0]
	if got.Destination != "/run/wendy/nan" || got.Source != nanAppSocketDir("com.example.app") || !slices.Contains(got.Options, "ro") {
		t.Fatalf("control socket mount = %+v; want the app's filtered socket directory, read-only", got)
	}
	if spec.Mounts[1].Source != "/var/lib/wendy/nan-clients/wa0123456789ab" {
		t.Errorf("the client directory mount changed: %+v", spec.Mounts[1])
	}
	if refreshIsolationPolicy(spec, &appconfig.AppConfig{AppID: "com.example.app"}) {
		t.Error("a second pass changed the spec again")
	}
}

func TestStartPolicyRequiresIsolationWrite(t *testing.T) {
	c, ctr, store := loadDeviceSpecContainer(t, []byte("{}"))
	store.updateErr = errors.New("write failed")
	for _, source := range []string{"/run/dbus", "/var/run/dbus/system_bus_socket", "/run/user/1000", "/run", "/run/wpa_supplicant/nan0"} {
		spec := &specs.Spec{Mounts: []specs.Mount{{Source: source, Destination: "/vendor", Type: "bind"}}}
		if err := c.persistStartPolicy(t.Context(), ctr, spec, &appconfig.AppConfig{AppID: "app"}, false, true); err == nil {
			t.Errorf("%s: expected mandatory write failure, got %v", source, err)
		}
		for _, m := range spec.Mounts {
			if m.Source == source {
				t.Errorf("retained %q", source)
			}
		}
	}
	if err := c.persistStartPolicy(t.Context(), ctr, &specs.Spec{}, &appconfig.AppConfig{AppID: "app"}, false, true); err != nil {
		t.Fatalf("resource tuning must remain optional: %v", err)
	}
}

func TestStartPolicyPreservesAudioAndProtectsDeviceDirectories(t *testing.T) {
	cfg := &appconfig.AppConfig{AppID: "app", Entitlements: []appconfig.Entitlement{{Type: appconfig.EntitlementAudio}}}
	spec := earlierIsolationSpec()
	audio := []specs.Mount{
		{Type: "bind", Source: "/run/user/1000/pipewire-0", Destination: "/run/pipewire/pipewire-0"},
		{Type: "bind", Source: "/run/user/1000/pulse/native", Destination: "/run/pipewire/pulse-native"},
		{Type: "bind", Source: "/run/wendy/proxy", Destination: "/var/run/dbus"},
	}
	spec.Mounts = append(spec.Mounts, audio...)
	dirs := []string{"/dev/snd", "/dev/input", "/dev/dri", "/dev/bus/usb"}
	for _, dir := range dirs {
		spec.Mounts = append(spec.Mounts, specs.Mount{Type: "bind", Source: dir, Destination: dir, Options: []string{"rbind"}})
	}
	refreshIsolationPolicy(spec, cfg)
	for _, m := range audio {
		savedMountOptions(t, spec, m.Destination)
	}
	for _, dir := range dirs {
		if !slices.Contains(savedMountOptions(t, spec, dir), "ro") {
			t.Errorf("%s missing ro", dir)
		}
	}
	if refreshIsolationPolicy(spec, cfg) {
		t.Fatal("second pass changed spec")
	}
	cfg.Entitlements = nil
	if !refreshIsolationPolicy(spec, cfg) {
		t.Fatal("retained session sockets without audio")
	}
	for _, m := range spec.Mounts {
		if m.Source == audio[0].Source || m.Source == audio[1].Source {
			t.Fatalf("unexpected audio mount %s", m.Source)
		}
	}
}
