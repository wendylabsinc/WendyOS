package containerd

import (
	"context"
	"fmt"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/google/uuid"
	"github.com/opencontainers/image-spec/identity"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// applyImageUser runs the container process as the image's USER (WDY-4448).
// An image that declares no user, or root, leaves the spec as it is. Any other
// user is resolved as Docker resolves it (see localoci.ResolveImageUser),
// reading names from the image's own /etc/passwd and /etc/group. A user or
// group the image does not define fails the create: the process never falls
// back to root.
func (c *Client) applyImageUser(ctx context.Context, spec *localoci.Spec, image containerd.Image, userSpec string, cfg *appconfig.AppConfig) error {
	if localoci.ImageUserIsRoot(userSpec) {
		return nil
	}
	user, err := c.resolveImageUser(ctx, image, userSpec)
	if err != nil {
		return err
	}
	if err := requireRootForDBusProxy(cfg, user, userSpec); err != nil {
		return err
	}
	localoci.SetProcessUser(spec, user)
	return nil
}

// requireRootForDBusProxy refuses a non-root app that has the avahi or
// bluetooth entitlement. Both reach D-Bus through an xdg-dbus-proxy the agent
// runs as root. A D-Bus client names its own user when it authenticates, and
// the bus rejects a name that is not the proxy's, so for such an app the
// entitlement would be granted and not work. Bluetooth in kernel mode uses HCI
// sockets, not D-Bus, and is let through.
func requireRootForDBusProxy(cfg *appconfig.AppConfig, user localoci.User, userSpec string) error {
	if user.UID == 0 {
		return nil
	}
	for _, ent := range cfg.Entitlements {
		usesProxy := ent.Type == appconfig.EntitlementAvahi ||
			(ent.Type == appconfig.EntitlementBluetooth && ent.Mode != "kernel")
		if usesProxy {
			return fmt.Errorf("the %s entitlement only works for an app that runs as root: its D-Bus proxy rejects other users, and this image declares USER %q; declare USER root in the image to use the entitlement", ent.Type, userSpec)
		}
	}
	return nil
}

func (c *Client) resolveImageUser(ctx context.Context, image containerd.Image, userSpec string) (localoci.User, error) {
	if !localoci.ImageUserNeedsRootfs(userSpec) {
		return localoci.ResolveImageUser("", userSpec)
	}
	diffIDs, err := image.RootFS(ctx)
	if err != nil {
		return localoci.User{}, fmt.Errorf("reading image layers to resolve USER %q: %w", userSpec, err)
	}
	// The lease keeps the temporary view from being collected while it is read.
	cleanupCtx := c.withNamespace(context.Background())
	ctx, doneLease, err := c.client.WithLease(ctx, leases.WithExpiration(unpackLeaseExpiration))
	if err != nil {
		return localoci.User{}, fmt.Errorf("creating lease to resolve USER %q: %w", userSpec, err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(cleanupCtx, unpackCleanupTimeout)
		defer cancel()
		_ = doneLease(ctx)
	}()
	sn := c.client.SnapshotService(c.snapshotter)
	return resolveImageUserInSnapshot(ctx, cleanupCtx, sn, identity.ChainID(diffIDs).String(), userSpec)
}

// imageUserSnapshotter is the part of a snapshotter that resolving USER needs.
type imageUserSnapshotter interface {
	View(context.Context, string, string, ...snapshots.Opt) ([]mount.Mount, error)
	Remove(context.Context, string) error
}

// resolveImageUserInSnapshot resolves userSpec against the rootfs of the
// committed snapshot parent, the image's top layer, through a read-only view.
// It runs before the container and its own snapshot exist, so an image whose
// user cannot be resolved is refused while the app's previous version still
// runs.
func resolveImageUserInSnapshot(ctx, cleanupCtx context.Context, sn imageUserSnapshotter, parent, userSpec string) (localoci.User, error) {
	key := "wendy-image-user-" + uuid.NewString()
	mounts, err := sn.View(ctx, key, parent)
	if err != nil {
		return localoci.User{}, fmt.Errorf("opening the image's files to resolve USER %q: %w", userSpec, err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(cleanupCtx, unpackCleanupTimeout)
		defer cancel()
		_ = sn.Remove(ctx, key)
	}()

	var user localoci.User
	var resolveErr error
	mountErr := withImageRootfs(ctx, mounts, func(rootfs string) error {
		user, resolveErr = localoci.ResolveImageUser(rootfs, userSpec)
		return nil
	})
	if resolveErr != nil {
		return localoci.User{}, resolveErr
	}
	if mountErr != nil {
		return localoci.User{}, fmt.Errorf("mounting the image's files to resolve USER %q: %w", userSpec, mountErr)
	}
	return user, nil
}

// withImageRootfs calls fn with a directory holding the rootfs that mounts
// describe. A single bind mount, as the view of a one-layer image is, already
// names that directory; anything else is mounted read-only for the call.
func withImageRootfs(ctx context.Context, mounts []mount.Mount, fn func(rootfs string) error) error {
	if len(mounts) == 1 && mounts[0].Type == "bind" {
		return fn(mounts[0].Source)
	}
	return mount.WithReadonlyTempMount(ctx, mounts, fn)
}
