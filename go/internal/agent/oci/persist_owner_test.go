package oci

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

func TestPreparePersistVolumes(t *testing.T) {
	old := PersistVolumeRoot
	PersistVolumeRoot = filepath.Join(t.TempDir(), "volumes")
	t.Cleanup(func() { PersistVolumeRoot = old })
	spec := DefaultSpec("rootfs", nil)
	if os.Geteuid() != 0 {
		spec.Process.User = User{UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}
	}
	cfg := &appconfig.AppConfig{AppID: "app", Entitlements: []appconfig.Entitlement{
		{Type: appconfig.EntitlementPersist, Name: "data", Path: "/data"},
		{Type: appconfig.EntitlementPersist, Name: "data", Path: "/also-data"},
	}}
	if err := ApplyEntitlements(spec, cfg, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := PreparePersistVolumes(spec, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(PersistVolumeRoot); !os.IsNotExist(err) {
		t.Fatalf("validation created a volume directory: %v", err)
	}
	if err := PreparePersistVolumes(spec, false); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(PersistVolumeRoot, "data")
	file := filepath.Join(dir, "state.db")
	if err := os.WriteFile(file, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, file} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		before := info.Sys().(*syscall.Stat_t)
		spec.Process.User = User{UID: 12345, GID: 6789}
		if err := PreparePersistVolumes(spec, false); err != nil {
			t.Fatal(err)
		}
		after, err := os.Lstat(path)
		if err != nil || after.Sys().(*syscall.Stat_t).Uid != before.Uid || after.Sys().(*syscall.Stat_t).Gid != before.Gid || after.Mode() != info.Mode() {
			t.Fatalf("another app changed ownership or permissions of %s: %v", path, err)
		}
	}
}

func TestPrepareVolumeRejectsNonDirectories(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "data")
	if err := os.Symlink(base, path); err != nil {
		t.Fatal(err)
	}
	for _, validate := range []bool{false, true} {
		if err := prepareVolume(path, User{UID: 1234}, validate); err == nil {
			t.Error("accepted a symlink as the shared volume")
		}
	}
}
