package oci

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

const (
	testPasswd = "root:x:0:0:root:/root:/bin/sh\n" +
		"app:x:1000:1001::/home/app:/bin/sh\n" +
		"svc:x:2000:2000::/nonexistent:/bin/false\n"
	// The group named "app" is not app's primary group and lists no members.
	testGroup = "root:x:0:\n" +
		"app:x:1000:\n" +
		"staff:x:1001:\n" +
		"video:x:44:app,svc\n" +
		"dialout:x:20:app\n" +
		"svc:x:2000:\n"
)

// imageRootfs writes files (path relative to the rootfs → content) under a
// fresh directory.
func imageRootfs(t *testing.T, files map[string]string) string {
	t.Helper()
	rootfs := t.TempDir()
	for name, content := range files {
		path := filepath.Join(rootfs, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return rootfs
}

func TestResolveImageUserForms(t *testing.T) {
	rootfs := imageRootfs(t, map[string]string{"etc/passwd": testPasswd, "etc/group": testGroup})
	cases := []struct {
		name string
		user string
		want User
	}{
		{"uid with a passwd entry takes its primary group and memberships", "1000", User{UID: 1000, GID: 1001, AdditionalGids: []uint32{44, 20}}},
		{"uid without a passwd entry is allowed", "4242", User{UID: 4242, GID: 4242, AdditionalGids: []uint32{}}},
		{"uid:gid", "1000:20", User{UID: 1000, GID: 20, AdditionalGids: []uint32{}}},
		{"uid:gid neither defined", "4242:4343", User{UID: 4242, GID: 4343, AdditionalGids: []uint32{}}},
		{"named user", "app", User{UID: 1000, GID: 1001, AdditionalGids: []uint32{44, 20}}},
		{"named user with one membership", "svc", User{UID: 2000, GID: 2000, AdditionalGids: []uint32{44}}},
		{"user:group", "app:video", User{UID: 1000, GID: 44, AdditionalGids: []uint32{}}},
		{"user:gid", "app:5", User{UID: 1000, GID: 5, AdditionalGids: []uint32{}}},
		{"uid:group", "4242:video", User{UID: 4242, GID: 44, AdditionalGids: []uint32{}}},
		{"empty image user", "", User{UID: 65532, GID: 65532}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveImageUser(rootfs, tc.user)
			if err != nil {
				t.Fatalf("ResolveImageUser(%q): %v", tc.user, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ResolveImageUser(%q) = %+v, want %+v", tc.user, got, tc.want)
			}
		})
	}
}

func TestResolveImageUserFailsClearly(t *testing.T) {
	rootfs := imageRootfs(t, map[string]string{
		"etc/passwd": testPasswd + "neg:x:-5:-5::/:/bin/sh\n",
		"etc/group":  testGroup,
	})
	noFiles := t.TempDir()
	cases := []struct {
		name   string
		rootfs string
		user   string
		want   string
	}{
		{"group only", rootfs, ":video", "a user is required"},
		{"unknown user", rootfs, "ghost", "unable to find user ghost"},
		{"unknown group", rootfs, "app:ghosts", "unable to find group ghosts"},
		{"unknown user with a known group", rootfs, "ghost:video", "unable to find user ghost"},
		{"named user in an image without /etc/passwd", noFiles, "app", "unable to find user app"},
		{"named group in an image without /etc/group", noFiles, "1000:video", "unable to find group video"},
		{"named user without a rootfs", "", "app", "unable to find user app"},
		{"uid too large", rootfs, "4294967296", "range"},
		{"negative gid", rootfs, "1000:-1", "range"},
		{"passwd entry out of range", rootfs, "neg", "out of range"},
		{"extra field", rootfs, "app:video:x", "unable to find group video:x"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveImageUser(tc.rootfs, tc.user)
			if err == nil {
				t.Fatalf("ResolveImageUser(%q) = %+v, want an error", tc.user, got)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), `"`+tc.user+`"`) {
				t.Fatalf("ResolveImageUser(%q) error = %q, want it to quote the USER and contain %q", tc.user, err, tc.want)
			}
		})
	}
}

func TestResolveImageUserWithoutFilesResolvesNumericIDs(t *testing.T) {
	for _, rootfs := range []string{"", t.TempDir()} {
		got, err := ResolveImageUser(rootfs, "65532:65532")
		want := User{UID: 65532, GID: 65532, AdditionalGids: []uint32{}}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("ResolveImageUser(%q, uid:gid) = %+v, %v; want %+v", rootfs, got, err, want)
		}
	}
	got, err := ResolveImageUser(t.TempDir(), "65532")
	want := User{UID: 65532, GID: 65532, AdditionalGids: []uint32{}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ResolveImageUser(uid) = %+v, %v; want %+v", got, err, want)
	}
}

// A symlinked /etc/passwd is followed inside the image, as the container
// itself would see it, and never out to the host's files.
func TestResolveImageUserKeepsSymlinksInsideRootfs(t *testing.T) {
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "passwd")
	if err := os.WriteFile(outside, []byte("hostuser:x:4242:4243::/:/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Each case links a path in the image (link) to the host file or its directory.
	for name, link := range map[string]struct{ path, target string }{
		"absolute":         {"etc/passwd", outside},
		"relative":         {"etc/passwd", "../../../../../../../../../../../../.." + outside},
		"parent directory": {"etc", outsideDir},
	} {
		t.Run(name, func(t *testing.T) {
			rootfs := t.TempDir()
			if err := os.MkdirAll(filepath.Dir(filepath.Join(rootfs, link.path)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(link.target, filepath.Join(rootfs, link.path)); err != nil {
				t.Fatal(err)
			}
			// Followed from the host, the link does reach the host file.
			if followed, err := os.ReadFile(filepath.Join(rootfs, "etc/passwd")); err != nil || !strings.Contains(string(followed), "hostuser") {
				t.Fatalf("test link does not reach the host file: %q, %v", followed, err)
			}
			if got, err := ResolveImageUser(rootfs, "hostuser"); err == nil {
				t.Fatalf("resolved %+v from a file outside the image", got)
			}
			if got, err := ResolveImageUser(rootfs, "4242"); err != nil || got.GID != 4242 {
				t.Fatalf("ResolveImageUser(4242) = %+v, %v; want the numeric fallback group", got, err)
			}

			// The same link resolves to the image's own copy of that path.
			inImage := filepath.Join(rootfs, outside)
			if err := os.MkdirAll(filepath.Dir(inImage), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(inImage, []byte("hostuser:x:7:8::/:/bin/sh\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := ResolveImageUser(rootfs, "hostuser")
			if err != nil || got.UID != 7 || got.GID != 8 {
				t.Fatalf("ResolveImageUser(hostuser) = %+v, %v; want 7:8 from inside the image", got, err)
			}
		})
	}
}

func TestResolveImageUserRefusesUnsafeFiles(t *testing.T) {
	cases := map[string]func(t *testing.T, passwd string){
		"fifo": func(t *testing.T, passwd string) {
			if err := syscall.Mkfifo(passwd, 0o644); err != nil {
				t.Skipf("cannot create a FIFO: %v", err)
			}
		},
		"directory": func(t *testing.T, passwd string) {
			if err := os.Mkdir(passwd, 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"oversized": func(t *testing.T, passwd string) {
			if err := os.WriteFile(passwd, []byte(testPasswd), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(passwd, maxImageUserFileBytes+1); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, plant := range cases {
		t.Run(name, func(t *testing.T) {
			rootfs := imageRootfs(t, map[string]string{"etc/group": testGroup})
			plant(t, filepath.Join(rootfs, "etc/passwd"))

			// Opening a FIFO with no writer would block forever.
			errc := make(chan error, 1)
			go func() {
				_, err := ResolveImageUser(rootfs, "app")
				errc <- err
			}()
			select {
			case err := <-errc:
				if err == nil || !strings.Contains(err.Error(), "/etc/passwd in the image") {
					t.Fatalf("error = %v, want /etc/passwd refused", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("ResolveImageUser blocked on an unsafe /etc/passwd")
			}
		})
	}
}

func TestImageUserResolvesUIDZero(t *testing.T) {
	rootfs := imageRootfs(t, map[string]string{
		"etc/passwd": testPasswd + "alias:x:0:77::/:/bin/sh\n",
		"etc/group":  testGroup,
	})
	for _, request := range []string{"root", "0", "root:root", "0:0", "root:0", "0:root", "0:5", "root:video", "alias", "00"} {
		if got, err := ResolveImageUser(rootfs, request); err != nil || got.UID != 0 {
			t.Errorf("ResolveImageUser(%q) = %+v, %v, want UID 0 for authorization", request, got, err)
		}
	}
}

func TestImageUserNeedsRootfs(t *testing.T) {
	for user, want := range map[string]bool{
		"": false, "root": false, "1000:1000": false, "0:5": false, ":5": false,
		"1000": true, "app": true, "app:5": true, "1000:video": true, "1000:": true, "root:video": true,
	} {
		if got := ImageUserNeedsRootfs(user); got != want {
			t.Errorf("ImageUserNeedsRootfs(%q) = %v, want %v", user, got, want)
		}
	}
}

// An image decides how many groups list its user. The count is bounded by
// what a process can have, and a group listed twice counts once.
func TestResolveImageUserBoundsGroups(t *testing.T) {
	groupFile := func(groups int) string {
		var b strings.Builder
		b.WriteString("twice:x:44:app\nagain:x:44:app\n")
		for i := 1; i < groups; i++ {
			fmt.Fprintf(&b, "g%d:x:%d:app\n", i, 100000+i)
		}
		return b.String()
	}

	rootfs := imageRootfs(t, map[string]string{"etc/passwd": testPasswd, "etc/group": groupFile(maxImageUserGroups)})
	user, err := ResolveImageUser(rootfs, "app")
	if err != nil || len(user.AdditionalGids) != maxImageUserGroups || user.AdditionalGids[0] != 44 || user.AdditionalGids[1] == 44 {
		t.Fatalf("ResolveImageUser = %d groups, %v; want %d with group 44 once", len(user.AdditionalGids), err, maxImageUserGroups)
	}
	spec := DefaultSpec("rootfs", nil)
	spec.Process.User.AdditionalGids = []uint32{audioGroupGID, 44}
	SetProcessUser(spec, user)
	// The primary group, the image's groups and the one group the image did not have.
	if got, want := len(spec.Process.User.AdditionalGids), 1+maxImageUserGroups+1; got != want {
		t.Fatalf("process has %d groups, want %d", got, want)
	}

	rootfs = imageRootfs(t, map[string]string{"etc/passwd": testPasswd, "etc/group": groupFile(maxImageUserGroups + 1)})
	if _, err := ResolveImageUser(rootfs, "app"); err == nil || !strings.Contains(err.Error(), "groups") {
		t.Fatalf("ResolveImageUser with too many groups: err = %v, want it refused", err)
	}
}

func TestSetProcessUserCapabilities(t *testing.T) {
	for _, kind := range []string{"", "audio", "camera", "display", "gpu"} {
		t.Run(kind, func(t *testing.T) {
			spec := DefaultSpec("rootfs", nil)
			if kind != "" {
				cfg := &appconfig.AppConfig{AppID: "test", Entitlements: []appconfig.Entitlement{{Type: kind}}}
				if err := ApplyEntitlements(spec, cfg, ApplyOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			SetProcessUser(spec, User{UID: 65532, GID: 65532})
			assertNoAppCapabilities(t, spec)
		})
	}
	// Binding ports below 1024 is the one capability networking needs.
	for mode, want := range map[string][]string{
		"none": nil, "": {"CAP_NET_BIND_SERVICE"}, "host": {"CAP_NET_BIND_SERVICE"},
		"bridge": {"CAP_NET_BIND_SERVICE"}, "virtual": {"CAP_NET_BIND_SERVICE"}, "mesh": {"CAP_NET_BIND_SERVICE"},
		"host-admin": {"CAP_NET_BIND_SERVICE", "CAP_NET_ADMIN"},
	} {
		spec := DefaultSpec("rootfs", nil)
		applyNetwork(spec, appconfig.Entitlement{Mode: mode}, "")
		SetProcessUser(spec, User{UID: 123, GID: 123})
		c := spec.Process.Capabilities
		for _, set := range [][]string{c.Effective, c.Permitted, c.Inheritable, c.Ambient, c.Bounding} {
			if !slices.Equal(set, want) {
				t.Errorf("network %q capability set = %v, want %v", mode, set, want)
			}
		}
	}
}

// Entitlements add supplementary groups for device and socket access. They
// survive setting the image's user, whichever is applied first.
func TestSetProcessUserKeepsEntitlementGroups(t *testing.T) {
	user := User{UID: 1000, GID: 1001, AdditionalGids: []uint32{44, 20}}

	entitlementsFirst := DefaultSpec("rootfs", nil)
	applyAudio(entitlementsFirst)
	applySystemAPIGroup := func(spec *Spec) {
		spec.Process.User.AdditionalGids = appendUnique(spec.Process.User.AdditionalGids, appSystemAPIGroupGID)
	}
	applySystemAPIGroup(entitlementsFirst)
	applyCamera(entitlementsFirst) // video group 44, which the image user is also in
	SetProcessUser(entitlementsFirst, user)

	userFirst := DefaultSpec("rootfs", nil)
	SetProcessUser(userFirst, user)
	applyAudio(userFirst)
	applySystemAPIGroup(userFirst)
	applyCamera(userFirst)

	want := User{UID: 1000, GID: 1001, AdditionalGids: []uint32{1001, 44, 20, audioGroupGID, appSystemAPIGroupGID}}
	for name, spec := range map[string]*Spec{"entitlements first": entitlementsFirst, "user first": userFirst} {
		if !reflect.DeepEqual(spec.Process.User, want) {
			t.Errorf("%s: user = %+v, want %+v", name, spec.Process.User, want)
		}
	}
}
