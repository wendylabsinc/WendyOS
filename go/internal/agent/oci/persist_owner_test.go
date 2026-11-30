package oci

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

type chownCall struct {
	name     string
	uid, gid int
}

// recordChown stands in for the ownership change, which needs root. It
// records each call under the entry's path from the volume's top and fails for
// the paths in failing.
func recordChown(volume string, calls *[]chownCall, failing ...string) func(*os.Root, string, int, int) error {
	return func(dir *os.Root, name string, uid, gid int) error {
		name, err := filepath.Rel(volume, filepath.Join(dir.Name(), name))
		if err != nil {
			return err
		}
		*calls = append(*calls, chownCall{name, uid, gid})
		for _, f := range failing {
			if f == name {
				return errors.New("operation not permitted")
			}
		}
		return nil
	}
}

func ownerUID(t *testing.T, path string) uint32 {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Uid
}

// volumeWithContent builds a volume as an app that ran as root left it, with
// links that lead out of it, and returns the volume and the outside directory.
func volumeWithContent(t *testing.T) (volume, outside string) {
	t.Helper()
	base := t.TempDir()
	volume, outside = filepath.Join(base, "volume"), filepath.Join(base, "outside")
	for _, dir := range []string{filepath.Join(volume, "models", "cache"), outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{
		filepath.Join(volume, "state.db"),
		filepath.Join(volume, "models", "cache", "weights.bin"),
		filepath.Join(outside, "host-secret"),
	} {
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"link-to-file": filepath.Join(outside, "host-secret"),
		"link-to-dir":  outside,
		"dangling":     "/nonexistent/target",
	} {
		if err := os.Symlink(target, filepath.Join(volume, link)); err != nil {
			t.Fatal(err)
		}
	}
	return volume, outside
}

// otherUID is a non-root user that does not own the test's files.
func otherUID(t *testing.T, path string) uint32 {
	t.Helper()
	return ownerUID(t, path) + 4242
}

func TestChownVolumeGivesANewVolumeToTheUser(t *testing.T) {
	volume := t.TempDir()
	uid := otherUID(t, volume)
	var calls []chownCall
	changed, err := chownVolume(volume, uid, 77, recordChown(volume, &calls))
	if err != nil || !changed {
		t.Fatalf("chownVolume = %v, %v; want changed", changed, err)
	}
	if want := []chownCall{{".", int(uid), 77}}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("chown calls = %v, want %v", calls, want)
	}
}

func TestChownVolumeGivesExistingContentToTheUser(t *testing.T) {
	volume, _ := volumeWithContent(t)
	uid := otherUID(t, volume)
	var calls []chownCall
	changed, err := chownVolume(volume, uid, 77, recordChown(volume, &calls))
	if err != nil || !changed {
		t.Fatalf("chownVolume = %v, %v; want changed", changed, err)
	}

	var names []string
	for _, call := range calls {
		if call.uid != int(uid) || call.gid != 77 {
			t.Errorf("chown(%q) to %d:%d, want %d:77", call.name, call.uid, call.gid, uid)
		}
		names = append(names, call.name)
	}
	// The top directory is last: it marks the volume as handed over.
	if last := names[len(names)-1]; last != "." {
		t.Errorf("last chown = %q, want the volume's top directory", last)
	}
	// Each entry once, symlinks as themselves; nothing reached through a link.
	sort.Strings(names)
	want := []string{".", "dangling", "link-to-dir", "link-to-file", "models", "models/cache", "models/cache/weights.bin", "state.db"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("chowned entries = %v, want %v", names, want)
	}
}

func TestChownVolumeLeavesAVolumeTheUserOwnsAlone(t *testing.T) {
	volume, _ := volumeWithContent(t)
	uid := ownerUID(t, volume)
	if uid == 0 {
		// Running as root: make a non-root user the owner of the top directory.
		uid = 4242
		if err := os.Lchown(volume, int(uid), int(uid)); err != nil {
			t.Skipf("cannot give the volume to another user: %v", err)
		}
	}
	// Unreadable content would fail a walk; a matching top directory skips it.
	if err := os.Chmod(filepath.Join(volume, "models"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(volume, "models"), 0o755) })

	var calls []chownCall
	changed, err := chownVolume(volume, uid, 77, recordChown(volume, &calls))
	if err != nil || changed || len(calls) != 0 {
		t.Fatalf("chownVolume = %v, %v with chown calls %v; want an untouched volume", changed, err, calls)
	}
}

func TestChownVolumeLeavesARootContainersVolumeAlone(t *testing.T) {
	volume, _ := volumeWithContent(t)
	var calls []chownCall
	changed, err := chownVolume(volume, 0, 0, recordChown(volume, &calls))
	if err != nil || changed || len(calls) != 0 {
		t.Fatalf("chownVolume = %v, %v with chown calls %v; want an untouched volume", changed, err, calls)
	}
	// A volume that does not exist is not looked at either.
	if changed, err := chownVolume(filepath.Join(volume, "missing"), 0, 0, recordChown(volume, &calls)); err != nil || changed {
		t.Fatalf("chownVolume(missing, root) = %v, %v", changed, err)
	}
}

// A failed entry is reported, the rest still change, and the top directory
// keeps its owner so the next deploy tries again.
func TestChownVolumeFailureIsRetriedOnTheNextDeploy(t *testing.T) {
	volume, _ := volumeWithContent(t)
	uid := otherUID(t, volume)
	var calls []chownCall
	changed, err := chownVolume(volume, uid, 77, recordChown(volume, &calls, "models/cache"))
	if err == nil || changed {
		t.Fatalf("chownVolume = %v, %v; want the failure reported", changed, err)
	}
	if !strings.Contains(err.Error(), "1 entries") || !strings.Contains(err.Error(), "operation not permitted") {
		t.Fatalf("error = %q, want the count and the cause", err)
	}
	seen := map[string]bool{}
	for _, call := range calls {
		seen[call.name] = true
	}
	if seen["."] {
		t.Fatal("the top directory changed owner although an entry failed")
	}
	for _, name := range []string{"models/cache/weights.bin", "state.db"} {
		if !seen[name] {
			t.Errorf("%s was not changed after another entry failed", name)
		}
	}
}

// An app that shares the volume may remove entries while it is walked; a
// vanished entry is not a failure, or the walk would repeat on every deploy.
func TestChownVolumeIgnoresEntriesRemovedMeanwhile(t *testing.T) {
	volume, _ := volumeWithContent(t)
	uid := otherUID(t, volume)
	var calls []chownCall
	record := recordChown(volume, &calls)
	changed, err := chownVolume(volume, uid, 77, func(root *os.Root, name string, uid, gid int) error {
		if name == "models" {
			// Gone before its owner changes, with everything below it.
			if err := os.RemoveAll(filepath.Join(volume, "models")); err != nil {
				t.Fatal(err)
			}
			return fs.ErrNotExist
		}
		return record(root, name, uid, gid)
	})
	if err != nil || !changed {
		t.Fatalf("chownVolume = %v, %v; want the volume handed over", changed, err)
	}
	if last := calls[len(calls)-1]; last.name != "." {
		t.Fatalf("last chown = %q, want the volume's top directory", last.name)
	}
}

func TestChownVolumeReportsAMissingVolume(t *testing.T) {
	volume := filepath.Join(t.TempDir(), "missing")
	var calls []chownCall
	changed, err := chownVolume(volume, 1000, 1000, recordChown(volume, &calls))
	if err == nil || changed || len(calls) != 0 {
		t.Fatalf("chownVolume = %v, %v with chown calls %v; want an error", changed, err, calls)
	}
}

// File names are bytes, not text: a directory whose name is not valid UTF-8
// is walked like any other.
func TestChownVolumeWalksNamesThatAreNotUTF8(t *testing.T) {
	volume := t.TempDir()
	odd := filepath.Join(volume, "caf\xe9")
	if err := os.Mkdir(odd, 0o755); err != nil {
		t.Skipf("this filesystem refuses the name: %v", err)
	}
	if err := os.WriteFile(filepath.Join(odd, "men\xfc"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	uid := otherUID(t, volume)
	var calls []chownCall
	changed, err := chownVolume(volume, uid, 77, recordChown(volume, &calls))
	if err != nil || !changed {
		t.Fatalf("chownVolume = %v, %v; want changed", changed, err)
	}
	want := []chownCall{{"caf\xe9", int(uid), 77}, {"caf\xe9/men\xfc", int(uid), 77}, {".", int(uid), 77}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("chown calls = %+q, want %+q", fmt.Sprint(calls), fmt.Sprint(want))
	}
}

// Each directory level is held open while the walk is below it, so the depth
// is bounded. A deeper tree is reported and the volume is not marked done.
func TestChownVolumeBoundsDirectoryDepth(t *testing.T) {
	volume := t.TempDir()
	deep := volume + strings.Repeat("/d", maxVolumeDepth+1)
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Skipf("cannot build a tree %d levels deep: %v", maxVolumeDepth+1, err)
	}
	uid := otherUID(t, volume)
	var calls []chownCall
	changed, err := chownVolume(volume, uid, 77, recordChown(volume, &calls))
	if err == nil || changed || !strings.Contains(err.Error(), "nest deeper") {
		t.Fatalf("chownVolume = %v, %v; want the depth reported", changed, err)
	}
	// Every directory down to the bound changed owner; the top did not.
	if len(calls) != maxVolumeDepth {
		t.Fatalf("%d entries changed owner, want %d", len(calls), maxVolumeDepth)
	}
	if last := calls[len(calls)-1].name; last == "." {
		t.Fatal("the top directory changed owner although the walk was cut short")
	}
}

// The real ownership change needs root and a second user ID, as on a device
// or in a user namespace that maps one:
//
//	unshare --map-root-user --map-auto --mount --fork go test -run ChownVolumeChangesRealOwners ./internal/agent/oci/
func TestChownVolumeChangesRealOwners(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("changing file owners needs root")
	}
	const uid, gid = 65532, 65533
	volume, outside := volumeWithContent(t)
	if err := os.Lchown(filepath.Join(volume, "state.db"), uid, gid); err != nil {
		t.Skipf("user %d is not available here: %v", uid, err)
	}
	if err := os.Lchown(filepath.Join(volume, "state.db"), 0, 0); err != nil {
		t.Fatal(err)
	}
	// Another filesystem mounted inside the volume is not part of it.
	mounted := filepath.Join(volume, "mounted")
	if err := os.Mkdir(mounted, 0o755); err != nil {
		t.Fatal(err)
	}
	inMount := ""
	if err := syscall.Mount("tmpfs", mounted, "tmpfs", 0, ""); err == nil {
		t.Cleanup(func() { _ = syscall.Unmount(mounted, 0) })
		inMount = filepath.Join(mounted, "file")
		if err := os.WriteFile(inMount, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	} else {
		t.Logf("not checking a nested mount: %v", err)
	}

	changed, err := ChownVolume(volume, uid, gid)
	if err != nil || !changed {
		t.Fatalf("ChownVolume = %v, %v; want changed", changed, err)
	}
	for _, name := range []string{".", "state.db", "models", "models/cache", "models/cache/weights.bin", "link-to-file", "link-to-dir", "dangling"} {
		info, err := os.Lstat(filepath.Join(volume, name))
		if err != nil {
			t.Fatal(err)
		}
		if st := info.Sys().(*syscall.Stat_t); st.Uid != uid || st.Gid != gid {
			t.Errorf("%s is owned by %d:%d, want %d:%d", name, st.Uid, st.Gid, uid, gid)
		}
	}
	unchanged := []string{outside, filepath.Join(outside, "host-secret")}
	if inMount != "" {
		unchanged = append(unchanged, mounted, inMount)
	}
	for _, path := range unchanged {
		if got := ownerUID(t, path); got != 0 {
			t.Errorf("%s is owned by %d; it is outside the volume and must stay root's", path, got)
		}
	}

	// The top directory now matches, so a second deploy does nothing.
	if err := os.Lchown(filepath.Join(volume, "state.db"), 0, 0); err != nil {
		t.Fatal(err)
	}
	if changed, err := ChownVolume(volume, uid, gid); err != nil || changed {
		t.Fatalf("second ChownVolume = %v, %v; want nothing changed", changed, err)
	}
	if got := ownerUID(t, filepath.Join(volume, "state.db")); got != 0 {
		t.Fatalf("second ChownVolume walked the volume: state.db is owned by %d", got)
	}
}

func TestPersistVolumesListsTheSpecsVolumes(t *testing.T) {
	old := PersistVolumeRoot
	PersistVolumeRoot = t.TempDir()
	t.Cleanup(func() { PersistVolumeRoot = old })

	spec := DefaultSpec("rootfs", nil)
	cfg := &appconfig.AppConfig{AppID: "app", Entitlements: []appconfig.Entitlement{
		{Type: appconfig.EntitlementPersist, Name: "data", Path: "/data"},
		{Type: appconfig.EntitlementPersist, Name: "models", Path: "/models"},
		{Type: appconfig.EntitlementPersist, Name: "data", Path: "/also-data"},
		{Type: appconfig.EntitlementPersist, Name: "..", Path: "/escape"},
		{Type: appconfig.EntitlementPersist, Name: "relative", Path: "relative"},
	}}
	if err := ApplyEntitlements(spec, cfg, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	// A bind mount from elsewhere is not a volume.
	spec.Mounts = append(spec.Mounts, Mount{Destination: "/x", Type: "bind", Source: filepath.Dir(PersistVolumeRoot)})

	want := []string{filepath.Join(PersistVolumeRoot, "data"), filepath.Join(PersistVolumeRoot, "models")}
	if got := PersistVolumes(spec); !reflect.DeepEqual(got, want) {
		t.Fatalf("PersistVolumes = %v, want %v", got, want)
	}
	for _, dir := range want {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Fatalf("volume %s was not created: %v", dir, err)
		}
	}
}
