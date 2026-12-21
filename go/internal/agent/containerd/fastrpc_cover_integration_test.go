//go:build linux

package containerd

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// WDY-4494 against a real containerd and runc. A camera app's /dev is the
// host's, so the -secure FastRPC nodes are there by name although the npu
// entitlement never grants them, and the device cgroup refuses them with
// EPERM. Qualcomm's FastRPC library opens the -secure name first and goes on
// to the granted node only when that name is missing, so the refusal cost the
// app its NPU. The stand-in nodes are the kernel's tun and loop-control
// devices, as in the device number test: real cgroup enforcement without a
// vendor NPU. Run under the private daemon of
// .github/scripts/test-containerd-regressions.sh.

const (
	fastRPCFixtureNode   = "/dev/fastrpc-wdy4494"
	fastRPCFixtureSecure = "/dev/fastrpc-wdy4494-secure"
)

// makeFastRPCFixture puts a grantable FastRPC node (tun, 10:200) and its
// -secure sibling (loop-control, 10:237) on the host's /dev, where the npu
// entitlement looks for them.
func makeFastRPCFixture(t *testing.T) {
	t.Helper()
	for path, minor := range map[string]uint32{fastRPCFixtureNode: 200, fastRPCFixtureSecure: 237} {
		_ = os.Remove(path) // left behind by a run that was killed
		if err := unix.Mknod(path, unix.S_IFCHR|0600, int(unix.Mkdev(10, minor))); err != nil {
			t.Fatalf("mknod %s: %v", path, err)
		}
		t.Cleanup(func() { _ = os.Remove(path) })
		// Keep both private fixture nodes accessible at the file level.
		// Only the granted pair may pass the real device cgroup check.
		if err := os.Chown(path, localoci.DefaultAppUserID, -1); err != nil {
			t.Fatal(err)
		}
	}
}

// fastRPCProbe is an entrypoint that says, before anything else, what the
// -secure name is and whether it opens, then idles until it is stopped.
const fastRPCProbe = `if [ -e ` + fastRPCFixtureSecure + ` ]; then /bin/busybox stat -c %t:%T ` + fastRPCFixtureSecure + `; else echo absent; fi
if /bin/busybox dd if=` + fastRPCFixtureSecure + ` of=/dev/null count=0 2>/dev/null; then echo opens; else echo refused; fi
` + shareAppIdle

func stopFastRPCApp(t *testing.T, c *Client, ctx context.Context, app string, done <-chan struct{}) {
	t.Helper()
	if err := c.StopContainer(ctx, app); err != nil {
		t.Fatalf("stopping %s: %v", app, err)
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("%s's output did not drain", app)
	}
}

func TestIntegrationCameraNPUAppOpensGrantedNodeBySecureFastRPCName(t *testing.T) {
	withoutHostAccelerators(t)
	c, ctx := newIntegrationClient(t)
	createReplaceTestImage(t, c, ctx)
	makeFastRPCFixture(t)

	const app = "camera-npu"
	createShareApp(t, c, ctx, app, "1", []appconfig.Entitlement{
		{Type: appconfig.EntitlementCamera}, {Type: appconfig.EntitlementNPU},
	}, fastRPCProbe)
	lines, done := startShareApp(t, c, ctx, app)

	// 10:200 is the granted node. Without the cover the name is the host's
	// -secure node, a:ed, and the open is refused.
	if device, open := firstLine(t, lines), firstLine(t, lines); device != "a:c8" || open != "opens" {
		t.Fatalf("the entrypoint found the -secure name as %s and its open %s, want a:c8 and opens", device, open)
	}

	// The cover is the container's alone: the host's name is still its own node.
	var st unix.Stat_t
	if err := unix.Stat(fastRPCFixtureSecure, &st); err != nil {
		t.Fatal(err)
	}
	if unix.Major(st.Rdev) != 10 || unix.Minor(st.Rdev) != 237 {
		t.Fatalf("the host's %s became %d:%d, want 10:237", fastRPCFixtureSecure, unix.Major(st.Rdev), unix.Minor(st.Rdev))
	}
	mountinfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(mountinfo, []byte(" "+fastRPCFixtureSecure+" ")) {
		t.Fatalf("the cover reached the host's mount namespace:\n%s", mountinfo)
	}
	stopFastRPCApp(t, c, ctx, app, done)
}

// An npu app without the host's /dev has no -secure name: the library finds
// it missing and opens the granted node. Nothing is covered there, and
// nothing is reported.
func TestIntegrationNPUAppWithoutHostDevHasNoSecureFastRPCNameToCover(t *testing.T) {
	withoutHostAccelerators(t)
	c, ctx := newIntegrationClient(t)
	createReplaceTestImage(t, c, ctx)
	makeFastRPCFixture(t)

	const app = "npu-alone"
	createShareApp(t, c, ctx, app, "1", []appconfig.Entitlement{{Type: appconfig.EntitlementNPU}}, fastRPCProbe)
	lines, done := startShareApp(t, c, ctx, app)
	if device := firstLine(t, lines); device != "absent" {
		t.Fatalf("the entrypoint found the -secure name as %s, want absent", device)
	}

	ctr, err := c.client.LoadContainer(ctx, app)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := ctr.Spec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	covers := secureFastRPCCovers(spec)
	if len(covers) == 0 {
		t.Fatal("the spec grants no FastRPC node; the fixture was not picked up")
	}
	covered, errs := coverSecureFastRPCNames(taskPID(t, c, ctx, app), covers)
	if len(covered) != 0 || len(errs) != 0 {
		t.Fatalf("covered %v with errors %v, want neither", covered, errs)
	}
	var stdout, stderr bytes.Buffer
	code, err := c.ExecInContainer(ctx, app, []string{"/bin/sh", "-c", "[ ! -e " + fastRPCFixtureSecure + " ]"}, false, nil, &stdout, &stderr, nil)
	if err != nil || code != 0 {
		t.Fatalf("the -secure name appeared in the container: exit=%d err=%v stderr=%q", code, err, &stderr)
	}
	stopFastRPCApp(t, c, ctx, app, done)
}
