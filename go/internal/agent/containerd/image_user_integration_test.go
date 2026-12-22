//go:build linux

package containerd

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/google/uuid"
	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"

	"github.com/wendylabsinc/wendy/go/internal/agent/localsocket"
	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/agent/trustedkeys"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// WDY-4448 checks the stored spec and the effective identity of real tasks.
// Run as root against a disposable containerd with busybox-static installed.
//
//	WENDY_CONTAINERD_INTEGRATION=/run/containerd/containerd.sock go test -run IntegrationImageUser ./internal/agent/containerd

const (
	userTestPasswd = "root:x:0:0:root:/root:/bin/sh\nalias:x:0:123::/:/bin/sh\napp:x:1000:1000::/home/app:/bin/sh\n"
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
		{name: "uid without a passwd entry", user: "65532", uid: 65532, gid: 65532, wantGroups: []uint32{65532, 29}},
		{name: "user and named group", user: "app:media", uid: 1000, gid: 27, wantGroups: []uint32{27, 29}},
		{name: "numeric uid and gid", user: "65532:65532", uid: 65532, gid: 65532, wantGroups: []uint32{65532, 29}},
		{name: "no user uses unprivileged defaults", user: "", uid: 65532, gid: 65532, wantGroups: []uint32{65532, 29}},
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
	for _, user := range []string{"ghost", "app:ghosts", "root", "alias", "0:44"} {
		t.Run(user, func(t *testing.T) {
			c, ctx := newIntegrationClient(t)
			good := userTestImage(t, c, ctx, "app")
			createdUser(t, c, ctx, "user-app", good.name, nil)

			bad := userTestImage(t, c, ctx, user)
			cfg := &appconfig.AppConfig{AppID: "user-app", Version: "2"}
			req := &agentpb.CreateContainerRequest{AppName: "user-app", ImageName: bad.name}
			name := user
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

func TestIntegrationImageUserRemappedRoot(t *testing.T) {
	c, ctx := newIntegrationClient(t)
	provisionTestIDs(t, c, "user-app", "")
	img := userTestImage(t, c, ctx, "root")
	oldRoot := localoci.PersistVolumeRoot
	localoci.PersistVolumeRoot = t.TempDir()
	t.Cleanup(func() { localoci.PersistVolumeRoot = oldRoot })
	cfg := &appconfig.AppConfig{AppID: "user-app", Entitlements: []appconfig.Entitlement{
		{Type: appconfig.EntitlementContainerRoot},
		{Type: appconfig.EntitlementPersist, Name: "mapped", Path: "/data"},
	}}
	req := &agentpb.CreateContainerRequest{AppName: cfg.AppID, ImageName: img.name}
	if err := c.CreateContainer(ctx, req, cfg); err == nil {
		t.Fatal("unkeyed caller granted container-root")
	}
	ctx = trustedkeys.WithCallerRole(ctx, trustedkeys.RoleOwner)
	if err := c.ValidateContainer(ctx, req, cfg); err != nil {
		t.Fatal(err)
	}
	volume := filepath.Join(localoci.PersistVolumeRoot, "mapped")
	if _, err := os.Stat(volume); !os.IsNotExist(err) {
		t.Fatalf("validation initialized the mapped volume: %v", err)
	}
	createdUser(t, c, ctx, cfg.AppID, img.name, cfg.Entitlements)
	stat := func(path string) error {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		owner := info.Sys().(*syscall.Stat_t)
		if owner.Uid != 131072 || owner.Gid != 262144 {
			t.Errorf("%s owner %d:%d, want mapped 131072:262144", path, owner.Uid, owner.Gid)
		}
		return nil
	}
	if err := stat(volume); err != nil {
		t.Fatal(err)
	}
	ctr, err := c.client.LoadContainer(ctx, cfg.AppID)
	if err != nil {
		t.Fatal(err)
	}
	info, err := ctr.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := ctr.Spec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.validateStoredIdentity(spec, info.Labels); err != nil {
		t.Fatal(err)
	}
	if len(spec.Linux.UIDMappings) != 1 || spec.Linux.UIDMappings[0].HostID != 131072 ||
		len(spec.Linux.GIDMappings) != 1 || spec.Linux.GIDMappings[0].HostID != 262144 || spec.Process.User.UID != 0 {
		t.Fatalf("container identity: %+v %+v", spec.Process.User, spec.Linux)
	}
	mounts, err := c.client.SnapshotService(info.Snapshotter).Mounts(ctx, info.SnapshotKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := mount.WithTempMount(ctx, mounts, func(root string) error {
		return stat(filepath.Join(root, "etc/passwd"))
	}); err != nil {
		t.Fatalf("verifying mapped rootfs: %v", err)
	}
}

func TestIntegrationImageUserBluetoothProxy(t *testing.T) {
	c, ctx := newIntegrationClient(t)
	proxies := &recordingProxyManager{dir: t.TempDir()}
	c.proxyManager = proxies
	bluetooth := []appconfig.Entitlement{{Type: appconfig.EntitlementBluetooth}}
	uid, _, _ := createdUser(t, c, ctx, "user-app", userTestImage(t, c, ctx, "65534:65534").name, bluetooth)
	if uid != 65534 || !reflect.DeepEqual(proxies.uids, []uint32{65534}) {
		t.Fatalf("container uid %d and proxy users %v, want 65534", uid, proxies.uids)
	}
}

// Only the first deployment initializes a named volume. A different app
// cannot change its ownership or that of existing data by mounting it.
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

	image := userTestImage(t, c, ctx, "app")
	cfg := &appconfig.AppConfig{AppID: "user-app", Entitlements: persist}
	req := &agentpb.CreateContainerRequest{AppName: "user-app", ImageName: image.name}
	if err := c.ValidateContainer(ctx, req, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(volume); !os.IsNotExist(err) {
		t.Fatalf("validation created a directory: %v", err)
	}
	createdUser(t, c, ctx, "user-app", image.name, persist)
	if got := owner(volume); got != 1000 {
		t.Fatalf("volume owner = %d, want 1000", got)
	}
	if err := os.WriteFile(state, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	createdUser(t, c, ctx, "other-app", userTestImage(t, c, ctx, "65532:65532").name, persist)
	if owner(volume) != 1000 || owner(state) != 0 {
		t.Fatal("second deploy changed existing volume or file ownership")
	}
}

// A blocked layer repair retries unpacking during replacement.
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

// Check task and exec credentials against the kernel, including the host IDs
// behind a user namespace. No application capabilities are needed for writes
// to the app's own new volume.
func TestIntegrationImageUserTaskAndExec(t *testing.T) {
	newIntegrationClient(t)
	for _, tc := range []struct {
		name, user                 string
		uid, gid, hostUID, hostGID int
	}{
		{"default", "", 65532, 65532, 65532, 65532},
		{"explicit", "12345:12346", 12345, 12346, 12345, 12346},
		{"mapped", "root", 0, 0, 131072, 262144},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, ctx := newIntegrationClient(t)
			previous := localoci.PersistVolumeRoot
			localoci.PersistVolumeRoot = t.TempDir()
			t.Cleanup(func() { localoci.PersistVolumeRoot = previous })
			const app = "identity"
			ents := []appconfig.Entitlement{{Type: appconfig.EntitlementPersist, Name: "data", Path: "/data"}}
			if tc.uid == 0 {
				ctx = trustedkeys.WithCallerRole(ctx, trustedkeys.RoleOwner)
				provisionTestIDs(t, c, app, "")
				ents = append(ents, appconfig.Entitlement{Type: appconfig.EntitlementContainerRoot})
			}
			createReplaceTestImageAs(t, c, ctx, tc.user)
			createShareApp(t, c, ctx, app, "1", ents, "echo ready; "+shareAppIdle)
			lines, done := startShareApp(t, c, ctx, app)
			if got := firstLine(t, lines); got != "ready" {
				t.Fatalf("entrypoint said %q", got)
			}
			pid := taskPID(t, c, ctx, app)
			status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
			if err != nil {
				t.Fatal(err)
			}
			checkKernelIdentity(t, string(status), tc.hostUID, tc.hostGID)
			var stdout, stderr bytes.Buffer
			timeout, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			code, err := c.ExecInContainer(timeout, app, []string{"/bin/sh", "-ec", "echo ok > /data/check; exec /bin/busybox cat /proc/self/status"}, false, nil, &stdout, &stderr, nil)
			if err != nil || code != 0 {
				t.Fatalf("exec: exit=%d, %v, stderr=%s", code, err, &stderr)
			}
			checkKernelIdentity(t, stdout.String(), tc.uid, tc.gid)
			written, err := os.Stat(filepath.Join(localoci.PersistVolumeRoot, "data/check"))
			if err != nil {
				t.Fatal(err)
			}
			stat := written.Sys().(*syscall.Stat_t)
			if int(stat.Uid) != tc.hostUID || int(stat.Gid) != tc.hostGID {
				t.Errorf("volume write from %d:%d, want %d:%d", stat.Uid, stat.Gid, tc.hostUID, tc.hostGID)
			}
			if err := c.StopContainer(ctx, app); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("task output did not drain")
			}
		})
	}
}

func checkKernelIdentity(t *testing.T, status string, uid, gid int) {
	t.Helper()
	for _, want := range []string{
		fmt.Sprintf("Uid:\t%d\t%d\t%d\t%d\n", uid, uid, uid, uid),
		fmt.Sprintf("Gid:\t%d\t%d\t%d\t%d\n", gid, gid, gid, gid),
		"CapInh:\t0000000000000000", "CapPrm:\t0000000000000000", "CapEff:\t0000000000000000",
		"CapBnd:\t0000000000000000", "CapAmb:\t0000000000000000", "NoNewPrivs:\t1",
	} {
		if !strings.Contains(status, want) {
			t.Errorf("missing %q in /proc/status", want)
		}
	}
}

func TestIntegrationImageUserAdminSocket(t *testing.T) {
	c, ctx := newIntegrationClient(t)
	createReplaceTestImage(t, c, ctx)
	old := localoci.AdminAgentSocketHostPath
	localoci.AdminAgentSocketHostPath = filepath.Join(shortTempDir(t), "agent.sock")
	t.Cleanup(func() { localoci.AdminAgentSocketHostPath = old })
	lis, err := localsocket.ListenAdmin(localoci.AdminAgentSocketHostPath, int(localoci.AdminSocketGID))
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	for _, name := range []string{"plain", "admin"} {
		var ents []appconfig.Entitlement
		want := "absent"
		if name == "admin" {
			ents = []appconfig.Entitlement{{Type: appconfig.EntitlementAdmin}}
			want = "available"
		}
		createShareApp(t, c, ctx, name, "1", ents, "if [ -S \"$WENDY_AGENT_SOCKET\" ] && [ -w \"$WENDY_AGENT_SOCKET\" ]; then echo available; else echo absent; fi")
		lines, done := startShareApp(t, c, ctx, name)
		if got := firstLine(t, lines); got != want {
			t.Errorf("%s socket = %s, want %s", name, got, want)
		}
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("task output did not drain")
		}
	}
}

// Jetson images leave device nodes to root, and the kernel recreates them at
// every boot, so each start has to open them to the app again.
func TestIntegrationImageUserOpensRootOnlyDevice(t *testing.T) {
	c, ctx := newIntegrationClient(t)
	const node = "/dev/i2c-97"
	if err := unix.Mknod(node, unix.S_IFCHR|0o600, int(unix.Mkdev(89, 97))); err != nil {
		t.Skipf("creating %s: %v", node, err)
	}
	t.Cleanup(func() { _ = os.Remove(node) })
	createReplaceTestImageAs(t, c, ctx, "")
	// No driver backs the node, so an open that passes the permission check
	// reports a missing device.
	createShareApp(t, c, ctx, "device-app", "1", []appconfig.Entitlement{
		{Type: appconfig.EntitlementI2C, Device: "i2c-97"}, {Type: appconfig.EntitlementNetwork, Mode: "host"},
	}, `if (exec 3<>/dev/i2c-97) 2>&1 | busybox grep -qi "permission denied"; then echo denied; else echo opened; fi; `+
		`if busybox timeout 1 busybox nc -l -p 81 2>&1 | busybox grep -qi "permission denied"; then echo denied; else echo bound; fi; `+shareAppIdle)
	for _, start := range []string{"first start", "start after a reboot"} {
		if err := os.Chown(node, 0, 0); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(node, 0o600); err != nil {
			t.Fatal(err)
		}
		lines, done := startShareApp(t, c, ctx, "device-app")
		if got := firstLine(t, lines); got != "opened" {
			t.Errorf("%s: device %s", start, got)
		}
		if got := firstLine(t, lines); got != "bound" {
			t.Errorf("%s: port 81 %s", start, got)
		}
		if err := c.StopContainer(ctx, "device-app"); err != nil {
			t.Fatal(err)
		}
		<-done
	}
}

// Volumes from before apps left root hold root's files. Without support for
// ID-mapped mounts the app still has to start.
func TestIntegrationImageUserUsesRootVolume(t *testing.T) {
	for _, user := range []string{"", "1000:27", "1000:0"} {
		t.Run("USER="+user, func(t *testing.T) {
			c, ctx := newIntegrationClient(t)
			oldRoot := localoci.PersistVolumeRoot
			localoci.PersistVolumeRoot = t.TempDir()
			t.Cleanup(func() { localoci.PersistVolumeRoot = oldRoot })
			volume := filepath.Join(localoci.PersistVolumeRoot, "data")
			if err := os.Mkdir(volume, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(volume, "state.db"), []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			want, disk := "writable", "old\nnew\nnew\n"
			if err := c.runtimeRemapsMounts(ctx); err != nil {
				t.Logf("checking the fallback: %v", err)
				want, disk = "denied", "old\n"
			}
			createReplaceTestImageAs(t, c, ctx, user)
			createShareApp(t, c, ctx, "volume-app", "1", []appconfig.Entitlement{
				{Type: appconfig.EntitlementPersist, Name: "data", Path: "/data"},
			}, `if (busybox grep -q old /data/state.db && echo new >> /data/state.db && echo x > /data/made && busybox chmod 600 /data/made) 2>/dev/null; `+
				`then echo writable; else echo denied; fi; `+shareAppIdle)
			for _, start := range []string{"first start", "restart"} {
				lines, done := startShareApp(t, c, ctx, "volume-app")
				if got := firstLine(t, lines); got != want {
					t.Errorf("%s: volume is %s, want %s", start, got, want)
				}
				if err := c.StopContainer(ctx, "volume-app"); err != nil {
					t.Fatal(err)
				}
				<-done
			}
			if got, err := os.ReadFile(filepath.Join(volume, "state.db")); err != nil || string(got) != disk {
				t.Errorf("state.db on disk = %q, %v; want %q", got, err, disk)
			}
			err := filepath.WalkDir(volume, func(path string, entry os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				info, err := entry.Info()
				if err != nil {
					return err
				}
				if stat := info.Sys().(*syscall.Stat_t); stat.Uid != 0 || stat.Gid != 0 {
					t.Errorf("%s belongs to %d:%d on disk, want root", path, stat.Uid, stat.Gid)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
