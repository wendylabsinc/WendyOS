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

	"github.com/wendylabsinc/wendy/go/internal/agent/dbusproxy"
	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// Resolve names against the image before deciding whether the identity is
// permitted. Neither a missing USER nor an entitlement can promote an app.
func (c *Client) applyImageUser(ctx context.Context, spec *localoci.Spec, image containerd.Image, userSpec string, cfg *appconfig.AppConfig) error {
	user, err := c.resolveImageUser(ctx, image, userSpec)
	if err != nil {
		return err
	}
	if err := c.authorizeImageUser(ctx, spec, cfg, user, userSpec); err != nil {
		return err
	}
	if hasBluetooth(cfg) || hasAvahi(cfg) {
		if err := dbusproxy.CheckClientUID(user.UID); err != nil {
			return err
		}
	}
	localoci.SetProcessUser(spec, user)
	// The default UID has no account in the image, so the runtime would set
	// HOME to "/", which the app cannot write.
	if userSpec == "" && !envHasKey(spec.Process.Env, "HOME") {
		spec.Process.Env = append(spec.Process.Env, "HOME=/tmp")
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
