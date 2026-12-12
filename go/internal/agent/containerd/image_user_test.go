package containerd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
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

// A user that needs no lookup is applied without reading the image at all,
// and a root image leaves the spec exactly as the entitlements left it.
func TestApplyImageUserWithoutLookup(t *testing.T) {
	c := &Client{}
	cases := []struct {
		user string
		want localoci.User
	}{
		{"", localoci.User{AdditionalGids: []uint32{29}}},
		{"root", localoci.User{AdditionalGids: []uint32{29}}},
		{"0:0", localoci.User{AdditionalGids: []uint32{29}}},
		{"65532:65532", localoci.User{UID: 65532, GID: 65532, AdditionalGids: []uint32{65532, 29}}},
	}
	for _, tc := range cases {
		spec := localoci.DefaultSpec("rootfs", nil)
		spec.Process.User.AdditionalGids = []uint32{29}
		if err := c.applyImageUser(context.Background(), spec, nil, tc.user, &appconfig.AppConfig{}); err != nil {
			t.Fatalf("applyImageUser(%q): %v", tc.user, err)
		}
		if !reflect.DeepEqual(spec.Process.User, tc.want) {
			t.Errorf("applyImageUser(%q): user = %+v, want %+v", tc.user, spec.Process.User, tc.want)
		}
	}
}

// The bluetooth and avahi D-Bus proxies run as root and the bus rejects a
// client that authenticates as anyone else, so a non-root app is refused
// rather than started with an entitlement that cannot work.
func TestApplyImageUserRefusesNonRootDBusProxyClients(t *testing.T) {
	c := &Client{}
	for _, entitlement := range []string{appconfig.EntitlementBluetooth, appconfig.EntitlementAvahi} {
		cfg := &appconfig.AppConfig{Entitlements: []appconfig.Entitlement{{Type: entitlement}}}

		spec := localoci.DefaultSpec("rootfs", nil)
		err := c.applyImageUser(context.Background(), spec, nil, "65532:65532", cfg)
		if err == nil || !strings.Contains(err.Error(), entitlement) || !strings.Contains(err.Error(), `USER "65532:65532"`) {
			t.Fatalf("%s as a non-root user: err = %v, want a refusal naming the entitlement and the USER", entitlement, err)
		}
		if spec.Process.User.UID != 0 {
			t.Fatalf("%s: a refused user was applied: %+v", entitlement, spec.Process.User)
		}

		// Root, however the image spells it, keeps the entitlement.
		for _, user := range []string{"", "root", "0:44"} {
			if err := c.applyImageUser(context.Background(), localoci.DefaultSpec("rootfs", nil), nil, user, cfg); err != nil {
				t.Fatalf("%s with USER %q: %v", entitlement, user, err)
			}
		}
	}
	// Entitlements that do not go through the proxy do not care who the app
	// runs as; Bluetooth in kernel mode talks to HCI sockets instead.
	for _, ent := range []appconfig.Entitlement{
		{Type: appconfig.EntitlementAudio},
		{Type: appconfig.EntitlementBluetooth, Mode: "kernel"},
	} {
		cfg := &appconfig.AppConfig{Entitlements: []appconfig.Entitlement{ent}}
		if err := c.applyImageUser(context.Background(), localoci.DefaultSpec("rootfs", nil), nil, "65532:65532", cfg); err != nil {
			t.Fatalf("%s (mode %q) as a non-root user: %v", ent.Type, ent.Mode, err)
		}
	}
}
