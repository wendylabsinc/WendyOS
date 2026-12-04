//go:build linux

package containerd

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/google/uuid"
	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// WDY-4448: a container runs as its image's USER. These tests create
// containers from locally assembled images and read back the stored spec; they
// start no task, so they need only root and the containerd socket:
//
//	WENDY_CONTAINERD_INTEGRATION=/run/containerd/containerd.sock go test -run IntegrationImageUser ./internal/agent/containerd

const (
	userTestPasswd = "root:x:0:0:root:/root:/bin/sh\napp:x:1000:1000::/home/app:/bin/sh\n"
	userTestGroup  = "root:x:0:\napp:x:1000:\nmedia:x:27:app\n"
)

func fileTar(t *testing.T, name, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// userTestImage assembles an image whose config declares user. Its
// /etc/passwd and /etc/group sit in different layers, so resolving the user
// needs the whole rootfs, not one layer.
func userTestImage(t *testing.T, c *Client, ctx context.Context, user string) integrationImage {
	t.Helper()
	img := integrationImage{name: "wendy-test/user-" + uuid.NewString()[:8] + ":local"}
	var diffIDs []digest.Digest
	for _, blob := range [][]byte{
		fileTar(t, "etc/passwd", userTestPasswd),
		fileTar(t, "etc/group", userTestGroup),
	} {
		dgst := digest.FromBytes(blob)
		if err := c.WriteLayer(ctx, dgst.String(), bytes.NewReader(blob), int64(len(blob))); err != nil {
			t.Fatal(err)
		}
		img.headers = append(img.headers, &agentpb.RunContainerLayerHeader{
			Digest: dgst.String(), DiffId: dgst.String(), Size: int64(len(blob)),
			Compression: agentpb.RunContainerLayerHeader_COMPRESSION_NONE,
		})
		diffIDs = append(diffIDs, dgst)
		img.chainIDs = append(img.chainIDs, identity.ChainID(diffIDs).String())
	}
	config, err := json.Marshal(ocispec.Image{
		Platform: ocispec.Platform{OS: "linux", Architecture: runtime.GOARCH},
		Config:   ocispec.ImageConfig{User: user, Cmd: []string{"/app"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	img.config = config
	assembleIntegrationImage(t, c, ctx, img)
	return img
}

// createdUser creates appID from image and returns the user in the spec the
// container was created with.
func createdUser(t *testing.T, c *Client, ctx context.Context, appID, image string, entitlements []appconfig.Entitlement) (uid, gid uint32, groups []uint32) {
	t.Helper()
	cfg := &appconfig.AppConfig{AppID: appID, Entitlements: entitlements}
	req := &agentpb.CreateContainerRequest{AppName: appID, ImageName: image}
	if err := c.CreateContainer(ctx, req, cfg); err != nil {
		t.Fatalf("CreateContainer: %v", err)
	}
	ctr, err := c.client.LoadContainer(ctx, appID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctr.Delete(context.WithoutCancel(ctx), containerd.WithSnapshotCleanup) })
	spec, err := ctr.Spec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return spec.Process.User.UID, spec.Process.User.GID, spec.Process.User.AdditionalGids
}

func TestIntegrationImageUserLandsInContainerSpec(t *testing.T) {
	newIntegrationClient(t) // skips the whole test, not each case, without a socket
	audio := []appconfig.Entitlement{{Type: appconfig.EntitlementAudio}}
	cases := []struct {
		name       string
		user       string
		uid, gid   uint32
		wantGroups []uint32
	}{
		// The image's groups come first, then the audio entitlement's group 29.
		{name: "named user", user: "app", uid: 1000, gid: 1000, wantGroups: []uint32{1000, 27, 29}},
		{name: "uid with a passwd entry", user: "1000", uid: 1000, gid: 1000, wantGroups: []uint32{1000, 27, 29}},
		{name: "uid without a passwd entry", user: "65532", uid: 65532, gid: 0, wantGroups: []uint32{0, 29}},
		{name: "user and named group", user: "app:media", uid: 1000, gid: 27, wantGroups: []uint32{27, 29}},
		{name: "numeric uid and gid", user: "65532:65532", uid: 65532, gid: 65532, wantGroups: []uint32{65532, 29}},
		{name: "no user stays root", user: "", wantGroups: []uint32{29}},
		{name: "root stays root", user: "root", wantGroups: []uint32{29}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, ctx := newIntegrationClient(t)
			image := userTestImage(t, c, ctx, tc.user)
			uid, gid, groups := createdUser(t, c, ctx, "user-app", image.name, audio)
			if uid != tc.uid || gid != tc.gid || !reflect.DeepEqual(groups, tc.wantGroups) {
				t.Fatalf("USER %q: spec user = %d:%d groups %v, want %d:%d groups %v",
					tc.user, uid, gid, groups, tc.uid, tc.gid, tc.wantGroups)
			}
		})
	}
}

// An image whose USER it does not define is refused, and refused before the
// container it would replace is touched.
func TestIntegrationImageUserUnknownRefusesDeploy(t *testing.T) {
	newIntegrationClient(t) // skips the whole test, not each case, without a socket
	for _, user := range []string{"ghost", "app:ghosts"} {
		t.Run(user, func(t *testing.T) {
			c, ctx := newIntegrationClient(t)
			good := userTestImage(t, c, ctx, "app")
			createdUser(t, c, ctx, "user-app", good.name, nil)

			bad := userTestImage(t, c, ctx, user)
			cfg := &appconfig.AppConfig{AppID: "user-app", Version: "2"}
			req := &agentpb.CreateContainerRequest{AppName: "user-app", ImageName: bad.name}
			name := user[strings.LastIndex(user, ":")+1:]
			for step, create := range map[string]func() error{
				"ValidateContainer": func() error { return c.ValidateContainer(ctx, req, cfg) },
				"CreateContainer":   func() error { return c.CreateContainer(ctx, req, cfg) },
			} {
				err := create()
				if err == nil || !strings.Contains(err.Error(), name) {
					t.Fatalf("%s = %v, want an error naming %q", step, err, name)
				}
			}

			ctr, err := c.client.LoadContainer(ctx, "user-app")
			if err != nil {
				t.Fatalf("the container being replaced is gone: %v", err)
			}
			info, err := ctr.Info(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if info.Image != normalizeImageName(good.name) {
				t.Fatalf("container image = %q, want the previous deploy's %q", info.Image, normalizeImageName(good.name))
			}
		})
	}
}

// The bluetooth D-Bus proxy only accepts root clients, so a non-root image
// with that entitlement is refused before any proxy is started or container
// created; an image that declares root deploys.
func TestIntegrationImageUserRefusedWithDBusProxyEntitlement(t *testing.T) {
	c, ctx := newIntegrationClient(t)
	proxies := &recordingProxyManager{dir: t.TempDir()}
	c.proxyManager = proxies
	bluetooth := []appconfig.Entitlement{{Type: appconfig.EntitlementBluetooth}}

	cfg := &appconfig.AppConfig{AppID: "user-app", Entitlements: bluetooth}
	req := &agentpb.CreateContainerRequest{AppName: "user-app", ImageName: userTestImage(t, c, ctx, "app").name}
	err := c.CreateContainer(ctx, req, cfg)
	if err == nil || !strings.Contains(err.Error(), "bluetooth entitlement only works for an app that runs as root") {
		t.Fatalf("CreateContainer = %v, want the non-root bluetooth app refused", err)
	}
	if len(proxies.started) != 0 {
		t.Fatalf("a D-Bus proxy was started for a refused deploy: %v", proxies.started)
	}
	if _, err := c.client.LoadContainer(ctx, "user-app"); err == nil {
		t.Fatal("a refused deploy created a container")
	}

	if uid, _, _ := createdUser(t, c, ctx, "user-app", userTestImage(t, c, ctx, "root").name, bluetooth); uid != 0 {
		t.Fatalf("root bluetooth app runs as uid %d", uid)
	}
}

// A persistent volume follows the app's non-root user once its container is
// created, with the content an earlier root deploy left in it. Validating a
// deploy changes nothing, and a root app's volume stays root's.
func TestIntegrationImageUserOwnsPersistVolume(t *testing.T) {
	c, ctx := newIntegrationClient(t)
	oldRoot := localoci.PersistVolumeRoot
	localoci.PersistVolumeRoot = t.TempDir()
	t.Cleanup(func() { localoci.PersistVolumeRoot = oldRoot })
	owner := func(path string) uint32 {
		t.Helper()
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info.Sys().(*syscall.Stat_t).Uid
	}
	probe := filepath.Join(localoci.PersistVolumeRoot, "probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(probe, 1000, 1000); err != nil {
		t.Skipf("user 1000 is not available (%v); run as real root or in a user namespace that maps it", err)
	}

	persist := []appconfig.Entitlement{{Type: appconfig.EntitlementPersist, Name: "data", Path: "/data"}}
	volume := filepath.Join(localoci.PersistVolumeRoot, "data")
	state := filepath.Join(volume, "state.db")

	createdUser(t, c, ctx, "root-app", userTestImage(t, c, ctx, "").name, persist)
	if err := os.WriteFile(state, []byte("x"), 0o600); err != nil {
		t.Fatalf("writing into the root app's volume: %v", err)
	}
	if got := owner(volume); got != 0 {
		t.Fatalf("root app's volume is owned by %d, want root", got)
	}

	image := userTestImage(t, c, ctx, "app")
	cfg := &appconfig.AppConfig{AppID: "user-app", Entitlements: persist}
	req := &agentpb.CreateContainerRequest{AppName: "user-app", ImageName: image.name}
	if err := c.ValidateContainer(ctx, req, cfg); err != nil {
		t.Fatalf("ValidateContainer: %v", err)
	}
	if got := owner(volume); got != 0 {
		t.Fatalf("validating a deploy gave the volume to %d", got)
	}

	createdUser(t, c, ctx, "user-app", image.name, persist)
	for _, path := range []string{volume, state} {
		if got := owner(path); got != 1000 {
			t.Errorf("%s is owned by %d, want the image user 1000", path, got)
		}
	}
}

// WDY-3799: while the layers are not stacked, the image's top layer alone
// holds /etc/group and no /etc/passwd, so the user is resolved only once the
// layers are repaired, after the old container is removed.
func TestIntegrationImageUserResolvedAfterLayerRepair(t *testing.T) {
	c, ctx := newIntegrationClient(t)
	img := userTestImage(t, c, ctx, "app")
	image, err := c.client.GetImage(ctx, normalizeImageName(img.name))
	if err != nil {
		t.Fatal(err)
	}
	detachLayers(t, c, ctx, img)
	if _, err := c.client.NewContainer(ctx, "user-app",
		containerd.WithImage(image),
		containerd.WithSnapshotter(c.snapshotter),
		containerd.WithNewSnapshot("user-app-old", image),
		containerd.WithSpec(&oci.Spec{}),
		containerd.WithContainerLabels(wendyLabels("user-app", "", "1", nil, nil, "", nil)),
	); err != nil {
		t.Fatalf("creating old container on the detached layers: %v", err)
	}

	uid, gid, groups := createdUser(t, c, ctx, "user-app", img.name, nil)
	if want := []uint32{1000, 27}; uid != 1000 || gid != 1000 || !reflect.DeepEqual(groups, want) {
		t.Fatalf("spec user = %d:%d groups %v, want 1000:1000 groups %v", uid, gid, groups, want)
	}
}
