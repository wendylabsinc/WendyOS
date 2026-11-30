//go:build linux

package containerd

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

// A container reads the hosts file through a single-file bind mount made when
// its task was created. An update written afterwards must show through that
// mount, or a service never learns the address of a sibling that starts or
// restarts after it (WDY-4452).
//
// Mounting needs a mount namespace of the test's own, so this is skipped
// without the privilege for one. To run it unprivileged:
//
//	unshare -Urm go test -run TestHostsFileUpdateShowsThroughABindMount ./internal/agent/containerd/
func TestHostsFileUpdateShowsThroughABindMount(t *testing.T) {
	// The namespace belongs to this thread alone. The thread is never unlocked,
	// so it ends with the test and takes the namespace and its mounts along.
	runtime.LockOSThread()
	if err := syscall.Unshare(syscall.CLONE_NEWNS); err != nil {
		runtime.UnlockOSThread()
		t.Skipf("needs its own mount namespace (run under unshare -Urm): %v", err)
	}
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		t.Skipf("cannot keep mounts private to the test: %v", err)
	}

	dir := t.TempDir()
	source := filepath.Join(dir, "hosts", "shop")
	etcHosts := filepath.Join(dir, "rootfs", "etc", "hosts")
	for _, d := range []string{filepath.Dir(source), filepath.Dir(etcHosts)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(etcHosts, []byte("# shipped in the image\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// What the service's create leaves: api already has its address.
	if err := writeHostsFile(source, map[string]string{"api": "10.143.211.146"}); err != nil {
		t.Fatalf("writeHostsFile: %v", err)
	}
	// The mount localoci.InjectHostsMount asks the runtime for: rbind, ro.
	if err := syscall.Mount(source, etcHosts, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		t.Fatalf("bind mount: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Unmount(etcHosts, syscall.MNT_DETACH) })
	if err := syscall.Mount("", etcHosts, "", syscall.MS_BIND|syscall.MS_REMOUNT|syscall.MS_RDONLY, ""); err != nil {
		t.Fatalf("read-only remount: %v", err)
	}

	inContainer := func() string {
		t.Helper()
		data, err := os.ReadFile(etcHosts)
		if err != nil {
			t.Fatalf("reading through the mount: %v", err)
		}
		return string(data)
	}
	if got, want := inContainer(), hostsLocalhostLine+"10.143.211.146\tapi\n"; got != want {
		t.Fatalf("through the mount at start: %q, want %q", got, want)
	}

	for _, step := range []struct {
		name string
		ips  map[string]string
		want string
	}{
		{"a sibling starts later", map[string]string{"api": "10.143.211.146", "worker": "10.143.211.147"},
			hostsLocalhostLine + "10.143.211.146\tapi\n10.143.211.147\tworker\n"},
		{"a sibling restarts with a new address", map[string]string{"api": "10.143.211.148", "worker": "10.143.211.147"},
			hostsLocalhostLine + "10.143.211.148\tapi\n10.143.211.147\tworker\n"},
		{"a sibling stops", map[string]string{"worker": "10.143.211.147"},
			hostsLocalhostLine + "10.143.211.147\tworker\n"},
	} {
		if err := writeHostsFile(source, step.ips); err != nil {
			t.Fatalf("%s: writeHostsFile: %v", step.name, err)
		}
		if got := inContainer(); got != step.want {
			t.Fatalf("%s: through the mount: %q, want %q", step.name, got, step.want)
		}
	}
}
