package containerd

import (
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/agent/trustedkeys"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// fakeImageUserSnapshotter serves one committed snapshot, the image's top
// layer, as a directory, the way a one-layer image's view is a bind mount.
type fakeImageUserSnapshotter struct {
	parent  string
	rootfs  string
	viewErr error
	live    map[string]bool
}

func (f *fakeImageUserSnapshotter) View(_ context.Context, key, parent string, _ ...snapshots.Opt) ([]mount.Mount, error) {
	if f.viewErr != nil {
		return nil, f.viewErr
	}
	if parent != f.parent {
		return nil, errors.New("unknown parent " + parent)
	}
	if f.live == nil {
		f.live = map[string]bool{}
	}
	f.live[key] = true
	return []mount.Mount{{Type: "bind", Source: f.rootfs, Options: []string{"ro", "rbind"}}}, nil
}

func (f *fakeImageUserSnapshotter) Remove(_ context.Context, key string) error {
	delete(f.live, key)
	return nil
}

func imageUserRootfs(t *testing.T) string {
	t.Helper()
	rootfs := t.TempDir()
	if err := os.Mkdir(filepath.Join(rootfs, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"passwd": "root:x:0:0:root:/root:/bin/sh\napp:x:1000:1000::/home/app:/bin/sh\n",
		"group":  "root:x:0:\napp:x:1000:\nmedia:x:27:app\n",
	} {
		if err := os.WriteFile(filepath.Join(rootfs, "etc", name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return rootfs
}

func TestResolveImageUserInSnapshotReadsTheImageRootfs(t *testing.T) {
	sn := &fakeImageUserSnapshotter{parent: "top-layer", rootfs: imageUserRootfs(t)}
	ctx := context.Background()

	got, err := resolveImageUserInSnapshot(ctx, ctx, sn, "top-layer", "app")
	want := localoci.User{UID: 1000, GID: 1000, AdditionalGids: []uint32{27}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("resolveImageUserInSnapshot = %+v, %v; want %+v", got, err, want)
	}
	if len(sn.live) != 0 {
		t.Fatalf("temporary view left behind: %v", sn.live)
	}

	if _, err := resolveImageUserInSnapshot(ctx, ctx, sn, "top-layer", "ghost"); err == nil || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("unknown user: err = %v, want it named", err)
	}
	if len(sn.live) != 0 {
		t.Fatalf("temporary view left behind after a failure: %v", sn.live)
	}
}

func TestResolveImageUserInSnapshotReportsUnreadableImage(t *testing.T) {
	sn := &fakeImageUserSnapshotter{viewErr: errors.New("snapshot does not exist")}
	ctx := context.Background()
	_, err := resolveImageUserInSnapshot(ctx, ctx, sn, "top-layer", "app")
	if err == nil || !strings.Contains(err.Error(), `USER "app"`) || !strings.Contains(err.Error(), "snapshot does not exist") {
		t.Fatalf("err = %v, want the USER and the cause", err)
	}
}

func TestApplyImageUserWithoutLookup(t *testing.T) {
	c := &Client{}
	for _, tc := range []struct {
		user string
		want localoci.User
	}{
		{"", localoci.User{UID: 65532, GID: 65532, AdditionalGids: []uint32{65532, 29}}},
		{"1234:9000", localoci.User{UID: 1234, GID: 9000, AdditionalGids: []uint32{9000, 29}}},
	} {
		spec := localoci.DefaultSpec("rootfs", nil)
		spec.Process.User.AdditionalGids = []uint32{29}
		if err := c.applyImageUser(t.Context(), spec, nil, tc.user, &appconfig.AppConfig{}); err != nil {
			t.Fatalf("applyImageUser(%q): %v", tc.user, err)
		}
		if !reflect.DeepEqual(spec.Process.User, tc.want) {
			t.Errorf("applyImageUser(%q): user = %+v, want %+v", tc.user, spec.Process.User, tc.want)
		}
	}
}

func TestImageCannotAuthorizeRoot(t *testing.T) {
	c := &Client{}
	for _, requested := range []string{"root", "0", "0:0", "root:0", "0:44", "00:123"} {
		for _, kind := range []string{"", "bluetooth", "avahi", "admin", "build"} {
			cfg := &appconfig.AppConfig{Entitlements: []appconfig.Entitlement{{Type: kind}}}
			spec := localoci.DefaultSpec("rootfs", nil)
			ctx := trustedkeys.WithCallerRole(t.Context(), trustedkeys.RoleOwner)
			err := c.applyImageUser(ctx, spec, nil, requested, cfg)
			if err == nil || !strings.Contains(err.Error(), "UID 0") || spec.Process.User.UID == 0 {
				t.Fatalf("USER %q with %q: err=%v, user=%+v", requested, kind, err, spec.Process.User)
			}
		}
	}
}

func TestImageUserForDBus(t *testing.T) {
	c := &Client{}
	for _, ent := range []appconfig.Entitlement{
		{Type: appconfig.EntitlementAvahi},
		{Type: appconfig.EntitlementBluetooth},
	} {
		spec := localoci.DefaultSpec("rootfs", nil)
		cfg := &appconfig.AppConfig{Entitlements: []appconfig.Entitlement{ent}}
		// daemon is an existing unprivileged account on Linux and macOS.
		account, err := user.Lookup("daemon")
		if err != nil {
			t.Skip(err)
		}
		if err := c.applyImageUser(t.Context(), spec, nil, account.Uid+":123", cfg); err != nil || spec.Process.User.UID == 0 {
			t.Fatalf("entitlement %+v: error %v user %+v", ent, err, spec.Process.User)
		}
		if err := c.applyImageUser(t.Context(), spec, nil, "2134567890:123", cfg); err == nil || !strings.Contains(err.Error(), "device account") {
			t.Fatalf("unregistered D-Bus UID for %+v: %v", ent, err)
		}
	}
}

// UID 65532 has no home directory in an image without a USER, so HOME would
// be "/", which it cannot write. ROS 2, for one, then fails to start.
func TestDefaultUserHasAWritableHome(t *testing.T) {
	c := &Client{}
	for _, tc := range []struct {
		user string
		env  []string
		want []string
	}{
		{"", nil, []string{"HOME=/tmp"}},
		{"", []string{"HOME=/data"}, []string{"HOME=/data"}},
		{"1234:1234", nil, nil},
	} {
		spec := localoci.DefaultSpec("rootfs", nil)
		spec.Process.Env = tc.env
		if err := c.applyImageUser(t.Context(), spec, nil, tc.user, &appconfig.AppConfig{}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(spec.Process.Env, tc.want) {
			t.Errorf("USER %q with env %v: env = %v, want %v", tc.user, tc.env, spec.Process.Env, tc.want)
		}
	}
}
